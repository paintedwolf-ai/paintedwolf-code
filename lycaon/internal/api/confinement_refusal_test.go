package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/commandinvoke"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/promptattach"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type specConfinementOperation struct {
	ID     string
	Method string
	Path   string
}

func loadConfinementDeclaredOperations(t *testing.T) map[string]specConfinementOperation {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	specPath := filepath.Join(filepath.Dir(file), "..", "..", "..", "docs", "openapi.yaml")
	raw, err := os.ReadFile(specPath)
	testutil.FailErr(t, "read bundled OpenAPI spec", err)
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `yaml:"operationId"`
			Responses   map[string]struct {
				ErrorCodes []string `yaml:"x-error-codes"`
			} `yaml:"responses"`
		} `yaml:"paths"`
	}
	testutil.FailErr(t, "parse bundled OpenAPI spec", yaml.Unmarshal(raw, &doc))

	declared := map[string]specConfinementOperation{}
	for path, methods := range doc.Paths {
		for method, spec := range methods {
			if spec.OperationID == "" {
				continue
			}
			r503, has503 := spec.Responses["503"]
			if !has503 || !slices.Contains(r503.ErrorCodes, string(wire.ApiErrorCodeConfinementUnavailable)) {
				continue
			}
			declared[spec.OperationID] = specConfinementOperation{
				ID:     spec.OperationID,
				Method: strings.ToUpper(method),
				Path:   path,
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("no OpenAPI operations declared confinement_unavailable")
	}
	return declared
}

func loadPlatformNotices(t *testing.T) *usernotice.Catalog {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	dir := filepath.Join(filepath.Dir(file), "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices")
	cfg, err := usernotice.LoadNoticeDir(dir)
	testutil.FailErr(t, "load platform user notices", err)
	return usernotice.NewCatalog(cfg)
}

type failingVideoDecoder struct {
	hits *atomic.Int32
	err  error
}

func (d failingVideoDecoder) OverviewVideo(context.Context, string, []byte) (promptattach.VideoOverview, error) {
	d.hits.Add(1)
	return promptattach.VideoOverview{}, d.err
}

type failingReceiptStore struct {
	hits *atomic.Int32
	err  error
}

func (s failingReceiptStore) Load(context.Context, string) (commandinvoke.Receipt, bool, error) {
	s.hits.Add(1)
	return commandinvoke.Receipt{}, false, s.err
}

func (s failingReceiptStore) Save(context.Context, commandinvoke.Receipt) error { return s.err }

func (s failingReceiptStore) DeleteExpired(context.Context) error { return nil }

func TestConfinementDeclaredOperationsRouteRefusalsToTyped503(t *testing.T) {
	declared := loadConfinementDeclaredOperations(t)
	notices := loadPlatformNotices(t)

	rawSentinel := "raw-kernel-errno-must-not-appear-on-wire"
	baseCause := fmt.Errorf("confined subprocess launch: %w: %w", confine.ErrNotConfined, &linuxsandbox.Unavailability{
		Code:    linuxsandbox.UnavailableUserNamespacesAppArmor,
		Detail:  rawSentinel,
		Remedy:  linuxsandbox.RemedyInstallPackage,
		Profile: linuxsandbox.AppArmorProfile,
	})

	// Browser boundary wraps ErrNotConfined in RejectError(BROWSER_UNAVAILABLE) so
	// agent tools keep BROWSER_UNAVAILABLE while HTTP callers still unwrap ErrNotConfined.
	browserCause := browserengine.RejectCause("BROWSER_UNAVAILABLE", map[string]any{
		"reason": "confinement_unavailable",
		"detail": rawSentinel,
	}, baseCause)
	var browserReject *browserengine.RejectError
	if !errors.As(browserCause, &browserReject) || browserReject.Code != "BROWSER_UNAVAILABLE" {
		t.Fatalf("browser boundary lost BROWSER_UNAVAILABLE: %v", browserCause)
	}
	if !errors.Is(browserCause, confine.ErrNotConfined) {
		t.Fatalf("browser boundary did not unwrap ErrNotConfined: %v", browserCause)
	}

	// Shared behavioral fixture 1: document-core backed operations (17 ops:
	// 11 editor-documents, 2 editor-secrets, 2 file-briefings, 2 session rewind).
	docFixture := newDocumentCoreRefusalFixture(t, notices, baseCause)

	// Shared behavioral fixture 2: browser video decoder / prompt attachment operations (2 ops).
	attachFixture := newAttachmentRefusalFixture(t, notices, browserCause)

	// Shared behavioral fixture 3: MCP & extension contribution operations (5 ops).
	mcpFixture := newMCPContributionRefusalFixture(t, notices, baseCause)

	type operationCase struct {
		srv   *hostapi.Server
		hits  *atomic.Int32
		build func(t *testing.T, method string) *http.Request
	}

	cases := map[string]operationCase{
		"openEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.projectURL+"/editor-documents", wire.OpenEditorDocumentRequest{
					RootID: docFixture.rootID, Path: "other.txt", ClientID: "window",
				})
			},
		},
		"replaceEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL, wire.ReplaceEditorDocumentRequest{
					ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: docFixture.doc.Revision,
					Content: "next\n", EOL: "lf",
				})
			},
		},
		"syncEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/sync", wire.SyncEditorDocumentRequest{
					ClientID: "window", Incarnation: uuid.NewString(), Epoch: docFixture.doc.Epoch,
				})
			},
		},
		"submitEditorDocumentUpdate": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/updates", wire.SubmitEditorDocumentUpdateRequest{
					ClientID: "window", ReplicaID: 1, OperationID: uuid.NewString(),
					Epoch: docFixture.doc.Epoch, Update: "AA==",
				})
			},
		},
		"discardEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/discard", wire.EditorDocumentCommandRequest{
					ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: docFixture.doc.Revision,
				})
			},
		},
		"reloadEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/reload", wire.EditorDocumentCommandRequest{
					ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: docFixture.doc.Revision,
				})
			},
		},
		"observeEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/observe", wire.ObserveEditorDocumentRequest{
					ClientID: "window",
				})
			},
		},
		"saveEditorDocument": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/save", wire.SaveEditorDocumentRequest{
					ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: docFixture.doc.Revision,
				})
			},
		},
		"createEditorDocumentSnapshot": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/snapshots", wire.PinEditorDocumentRequest{})
			},
		},
		"resolveEditorDocumentConflict": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/resolve", wire.ResolveEditorDocumentRequest{
					ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: docFixture.doc.Revision,
					DiskSHA256: docFixture.doc.BaseSHA256, Content: "resolved\n", EOL: "lf",
				})
			},
		},
		"revertEditorDocumentChange": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/changes/"+docFixture.changeOpID+"/revert", wire.RevertEditorDocumentChangeRequest{
					ClientID: "window", OperationID: uuid.NewString(), Epoch: docFixture.doc.Epoch,
				})
			},
		},
		"previewEditorSecretMark": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/secret-spans/preview", wire.SecretMarkRange{
					Revision: docFixture.doc.Revision, Start: 0, End: 5,
				})
			},
		},
		"markEditorSecret": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.docURL+"/secret-spans/mark", wire.SecretMarkRequest{
					Revision: docFixture.doc.Revision, Start: 0, End: 5, Label: "token",
				})
			},
		},
		"getFileBriefing": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				q := url.Values{
					"root_id":           {docFixture.rootID},
					"path":              {"content.txt"},
					"presentation":      {"document"},
					"document_id":       {docFixture.doc.ID},
					"document_revision": {strconv.FormatInt(docFixture.doc.Revision, 10)},
				}
				return contractfixture.NewAuthedRequest(method, docFixture.projectURL+"/source/file-briefings?"+q.Encode(), nil)
			},
		},
		"requestFileBriefing": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, docFixture.projectURL+"/source/file-briefings", wire.FileBriefingRequest{
					RootID: docFixture.rootID, Path: "content.txt", Presentation: wire.FileBriefingPresentationDocument,
					DocumentID: docFixture.doc.ID, DocumentRevision: int(docFixture.doc.Revision),
				})
			},
		},
		"previewSessionRewind": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/sessions/"+docFixture.sessionID+"/rewind/preview", wire.RewindPreviewRequest{
					MessageID: docFixture.anchorMsgID,
				})
			},
		},
		"rewindSession": {
			srv: docFixture.srv, hits: &docFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/sessions/"+docFixture.sessionID+"/rewind", wire.RewindSessionRequest{
					OperationID: uuid.NewString(), MessageID: docFixture.anchorMsgID, PlanDigest: "preview-digest",
				})
			},
		},
		"uploadAttachment": {
			srv: attachFixture.srv, hits: &attachFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				mp4Header := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0x00, 0x00, 0x00, 0x00, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}
				req := contractfixture.NewAuthedRequest(method, "/v1/projects/"+attachFixture.projectID+"/attachments?filename=clip.mp4&mime=video/mp4", bytes.NewReader(mp4Header))
				req.Header.Set("Content-Type", "application/octet-stream")
				return req
			},
		},
		"sendPrompt": {
			srv: attachFixture.srv, hits: &attachFixture.hits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/sessions/"+attachFixture.sessionID+"/prompt", wire.PromptRequest{
					OperationID: uuid.NewString(),
					Attachments: []wire.PromptAttachmentRef{{BlobID: attachFixture.videoBlobID}},
				})
			},
		},
		"listMcpProviderTools": {
			srv: mcpFixture.mcpSrv, hits: &mcpFixture.mcpHits,
			build: func(t *testing.T, method string) *http.Request {
				return contractfixture.NewAuthedRequest(method, "/v1/mcp/providers/svca/tools", nil)
			},
		},
		"invokeProjectCommand": {
			srv: mcpFixture.projCmdSrv, hits: &mcpFixture.projCmdHits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/projects/"+mcpFixture.projCmdProjectID+"/commands/"+url.PathEscape(mcpFixture.sessionCmdID)+"/invoke", wire.CommandInvokeRequest{
					OperationID: uuid.NewString(), FrameRevision: mcpFixture.frameRev,
				})
			},
		},
		"invokeSessionCommand": {
			srv: mcpFixture.contribSrv, hits: &mcpFixture.contribHits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/sessions/"+mcpFixture.sessionID+"/commands/"+url.PathEscape(mcpFixture.sessionCmdID)+"/invoke", wire.CommandInvokeRequest{
					OperationID: uuid.NewString(), FrameRevision: mcpFixture.frameRev,
				})
			},
		},
		"resolveContributionChoices": {
			srv: mcpFixture.contribSrv, hits: &mcpFixture.contribHits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/projects/"+mcpFixture.projectID+"/commands/"+url.PathEscape(mcpFixture.choiceCmdID)+"/choices/pick", wire.ContributionChoiceRequest{
					FrameRevision: mcpFixture.frameRev,
				})
			},
		},
		"searchContributionSource": {
			srv: mcpFixture.contribSrv, hits: &mcpFixture.contribHits,
			build: func(t *testing.T, method string) *http.Request {
				return jsonReq(t, method, "/v1/projects/"+mcpFixture.projectID+"/contribution-search/"+url.PathEscape(mcpFixture.searchSrcID), wire.ContributionSearchRequest{
					FrameRevision: mcpFixture.frameRev, Query: "issue",
				})
			},
		},
	}

	opIDs := make([]string, 0, len(declared))
	for id := range declared {
		opIDs = append(opIDs, id)
	}
	sort.Strings(opIDs)

	for _, id := range opIDs {
		tc, ok := cases[id]
		if !ok {
			t.Errorf("OpenAPI operation %q declares confinement_unavailable but has no routed behavioral case", id)
			continue
		}
		op := declared[id]
		t.Run(id, func(t *testing.T) {
			before := tc.hits.Load()
			rec := httptest.NewRecorder()
			tc.srv.ServeHTTP(rec, tc.build(t, op.Method))
			if tc.hits.Load() <= before {
				t.Fatalf("%s %s did not reach the injected confinement refusal boundary (status=%d body=%s)", op.Method, op.Path, rec.Code, rec.Body.String())
			}
			assertTypedConfinement503(t, rec, rawSentinel)
		})
	}
	for id := range cases {
		if _, ok := declared[id]; !ok {
			t.Errorf("test case %q no longer declares confinement_unavailable in OpenAPI", id)
		}
	}

	// Negative-detection evidence: broken route or wrong method cannot pass as 503 confinement_unavailable.
	t.Run("broken route is detected", func(t *testing.T) {
		before := docFixture.hits.Load()
		rec := httptest.NewRecorder()
		docFixture.srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodDelete, docFixture.projectURL+"/editor-documents", nil))
		if rec.Code != http.StatusMethodNotAllowed || docFixture.hits.Load() != before {
			t.Fatalf("wrong method = %d hitsDelta=%d, want 405 and 0 hits", rec.Code, docFixture.hits.Load()-before)
		}
		rec = httptest.NewRecorder()
		docFixture.srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, docFixture.projectURL+"/editor-documents-missing", nil))
		if rec.Code != http.StatusNotFound || docFixture.hits.Load() != before {
			t.Fatalf("missing path = %d hitsDelta=%d, want 404 and 0 hits", rec.Code, docFixture.hits.Load()-before)
		}
	})
}

func assertTypedConfinement503(t *testing.T, rec *httptest.ResponseRecorder, rawSentinel string) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), rawSentinel) {
		t.Fatalf("wire response leaked raw diagnostic detail: %s", rec.Body.String())
	}
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeConfinementUnavailable {
		t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeConfinementUnavailable)
	}
	if body.Details["reason"] != linuxsandbox.UnavailableUserNamespacesAppArmor {
		t.Fatalf("details.reason = %v, want %q", body.Details["reason"], linuxsandbox.UnavailableUserNamespacesAppArmor)
	}
	if body.Details["remedy"] != string(linuxsandbox.RemedyInstallPackage) {
		t.Fatalf("details.remedy = %v, want %q", body.Details["remedy"], linuxsandbox.RemedyInstallPackage)
	}
	if body.Details["profile"] != linuxsandbox.AppArmorProfile {
		t.Fatalf("details.profile = %v, want %q", body.Details["profile"], linuxsandbox.AppArmorProfile)
	}
	if body.Title == "" || body.Message == "" || body.SuggestedAction == "" {
		t.Fatalf("incomplete rendered notice: %+v", body)
	}
	if body.Tier != wire.NoticeTierNonCatastrophic || body.Scope != wire.NoticeScopeApp {
		t.Fatalf("placement = (%q, %q), want (non_catastrophic, app)", body.Tier, body.Scope)
	}
}

func jsonReq(t *testing.T, method, target string, payload any) *http.Request {
	t.Helper()
	data, err := json.Marshal(payload)
	testutil.FailErr(t, "marshal request", err)
	return contractfixture.NewAuthedRequest(method, target, bytes.NewReader(data))
}

type docCoreFixture struct {
	srv         *hostapi.Server
	projectURL  string
	docURL      string
	rootID      string
	doc         wire.EditorDocument
	changeOpID  string
	sessionID   string
	anchorMsgID string
	hits        atomic.Int32
}

func newDocumentCoreRefusalFixture(t *testing.T, notices *usernotice.Catalog, cause error) *docCoreFixture {
	t.Helper()
	ledger, database, withLedger := contractfixture.TestSourceLedger(t)
	sqlStore := sessionstore.NewSQL(database)
	var editorSvc *editordoc.Service
	srv := contractfixture.NewTestServer(t, withLedger, contractfixture.WithSessionStore(sqlStore), func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
		editorSvc = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects)
		d.Source.EditorDocuments = editorSvc
		d.Core.Sessions.Chats.Rewinds.SetSourceRewinds(sourcerewind.NewCoordinator(ledger, editorSvc))
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)

	dir := t.TempDir()
	testutil.FailErr(t, "write content.txt", os.WriteFile(filepath.Join(dir, "content.txt"), []byte("hello world\n"), 0o600))
	testutil.FailErr(t, "write other.txt", os.WriteFile(filepath.Join(dir, "other.txt"), []byte("other file\n"), 0o600))
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, dir)
	testutil.FailErr(t, "create project", err)
	projectURL := "/v1/projects/" + p.ID

	// Open and edit content.txt once while the real document core is running so
	// we have a persisted document, change operation id, and rewindable session turn.
	openW := contractfixture.SourceJSONRequest(t, srv, http.MethodPost, projectURL+"/editor-documents", wire.OpenEditorDocumentRequest{
		Path: "content.txt", RootID: p.Roots[0].ID, ClientID: "window",
	})
	doc := contractfixture.DecodeSourceDocument(t, openW)
	docURL := projectURL + "/editor-documents/" + doc.ID

	sess := contractfixture.CreateSessionAtPathOnServer(t, srv, dir, wire.SessionPostureBuild)
	anchorID := uuid.NewString()
	testutil.FailErr(t, "append user anchor", sqlStore.AppendMessage(t.Context(), sess.ID, wire.Message{
		ID: anchorID, Role: wire.RoleUser, Content: "edit content",
	}))

	changeOpID := uuid.NewString()
	replaceW := contractfixture.SourceJSONRequest(t, srv, http.MethodPut, docURL, wire.ReplaceEditorDocumentRequest{
		ClientID: "window", OperationID: changeOpID, ExpectedRevision: doc.Revision,
		Content: "hello edited\n", EOL: "lf", SessionID: &sess.ID,
	})
	doc = contractfixture.DecodeSourceDocument(t, replaceW)
	saveW := contractfixture.SourceJSONRequest(t, srv, http.MethodPost, docURL+"/save", wire.SaveEditorDocumentRequest{
		ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision, SessionID: sess.ID,
	})
	doc = contractfixture.DecodeSourceDocument(t, saveW)

	f := &docCoreFixture{
		srv: srv, projectURL: projectURL, docURL: docURL, rootID: p.Roots[0].ID,
		doc: doc, changeOpID: changeOpID, sessionID: sess.ID, anchorMsgID: anchorID,
	}
	// Inject confinement refusal at the document-core boundary for all subsequent calls.
	editorSvc.SetEngineFactory(func(context.Context) (*documentcore.Engine, error) {
		f.hits.Add(1)
		return nil, cause
	})
	return f
}

type attachRefusalFixture struct {
	srv         *hostapi.Server
	projectID   string
	sessionID   string
	videoBlobID string
	hits        atomic.Int32
}

func newAttachmentRefusalFixture(t *testing.T, notices *usernotice.Catalog, browserCause error) *attachRefusalFixture {
	t.Helper()
	f := &attachRefusalFixture{}
	srv := contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
		d.Source.Video = failingVideoDecoder{hits: &f.hits, err: browserCause}
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)
	dir := t.TempDir()
	sess := contractfixture.CreateSessionAtPathOnServer(t, srv, dir, wire.SessionPostureBuild)
	store, ok := srv.Admin.Prompt.Attachments.AttachmentStore(t.Context(), sess.ProjectID)
	if !ok {
		t.Fatal("attachment store unavailable in fixture")
	}
	mp4Header := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0x00, 0x00, 0x00, 0x00, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}
	blob, err := store.Put("clip.mp4", bytes.NewReader(mp4Header), promptattach.DefaultCaps().Materialization.MaxBody)
	testutil.FailErr(t, "stage video blob", err)
	testutil.FailErr(t, "record attachment blob", srv.Admin.Prompt.Attachments.AttachmentBlobs.RecordPromptAttachmentBlob(t.Context(), sess.ProjectID, blob.ID, blob.Size))
	f.srv = srv
	f.projectID = sess.ProjectID
	f.sessionID = sess.ID
	f.videoBlobID = blob.ID
	return f
}

type mcpContribFixture struct {
	mcpSrv           *hostapi.Server
	mcpHits          atomic.Int32
	contribSrv       *hostapi.Server
	contribHits      atomic.Int32
	projCmdSrv       *hostapi.Server
	projCmdHits      atomic.Int32
	projCmdProjectID string
	projectID        string
	sessionID        string
	frameRev         string
	sessionCmdID     string
	choiceCmdID      string
	searchSrcID      string
}

type countingConnector struct {
	base    *mcptest.Connector
	hits    *atomic.Int32
	connErr error
	callErr error
}

func (c *countingConnector) Connect(ctx context.Context, entry mcp.MCPProviderEntry, opts mcp.ConnectOpts) (mcp.ProviderSession, error) {
	if c.connErr != nil {
		c.hits.Add(1)
		return nil, c.connErr
	}
	sess, err := c.base.Connect(ctx, entry, opts)
	if err != nil {
		return nil, err
	}
	return &countingMCPSession{ProviderSession: sess, hits: c.hits, callErr: c.callErr}, nil
}

type countingMCPSession struct {
	mcp.ProviderSession
	hits    *atomic.Int32
	callErr error
}

func (s *countingMCPSession) CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	if s.callErr != nil {
		s.hits.Add(1)
		return nil, s.callErr
	}
	return s.ProviderSession.CallTool(ctx, name, args)
}

func newMCPContributionRefusalFixture(t *testing.T, notices *usernotice.Catalog, cause error) *mcpContribFixture {
	t.Helper()
	f := &mcpContribFixture{}

	// 1. listMcpProviderTools: MCP connector fails with confinement refusal.
	contractfixture.StageMCPDistroBody(t, "svca", contractfixture.StdioMCPDistroBody)
	mcpReg, err := mcp.NewRuntime(mcp.RuntimeOptions{
		StatePath:          t.TempDir(),
		GlobalOverridePath: filepath.Join(t.TempDir(), "mcp.yaml"),
		Connector:          &countingConnector{hits: &f.mcpHits, connErr: cause},
	})
	testutil.FailErr(t, "mcp runtime", err)
	toolReg := tools.NewDefaultRegistry()
	mcpReg.Tools.SetToolRegistry(toolReg)
	testutil.FailErr(t, "load mcp catalog", mcpReg.Catalog.Load(t.Context()))
	t.Cleanup(func() { _ = mcpReg.Close(t.Context()) })
	f.mcpSrv = contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
		d.External.MCP = mcpReg
	})
	contractfixture.StopBackgroundOnCleanup(t, f.mcpSrv)

	// 2. Contribution operations: MCP connects for discovery (ready) then CallTool fails with cause.
	callConnector := &countingConnector{
		base: &mcptest.Connector{
			Tools: map[string][]*sdkmcp.Tool{
				"svca": {{Name: "query", Description: "query", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}},
			},
		},
		hits:    &f.contribHits,
		callErr: cause,
	}
	contribMCPReg, err := mcp.NewRuntime(mcp.RuntimeOptions{
		StatePath:          t.TempDir(),
		GlobalOverridePath: filepath.Join(t.TempDir(), "mcp.yaml"),
		Connector:          callConnector,
	})
	testutil.FailErr(t, "contrib mcp runtime", err)
	contribMCPReg.Tools.SetToolRegistry(tools.NewDefaultRegistry())
	testutil.FailErr(t, "load contrib mcp catalog", contribMCPReg.Catalog.Load(t.Context()))
	t.Cleanup(func() { _ = contribMCPReg.Close(t.Context()) })

	dir := t.TempDir()
	packDir := filepath.Join(dir, ".paintedwolf", "extensions", "acme", "reviewer")
	writePackFile := func(rel, content string) {
		full := filepath.Join(packDir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(content), 0o600))
	}
	writePackFile("pack.yaml", "id: acme/reviewer\nname: Reviewer\nversion: 1.0.0\n")
	writePackFile("contributions/mcp-requirements/tracker.yaml",
		"id: acme/reviewer:tracker\nprovider_id: svca\nrequired_tools: [query]\npurpose: Query tracker\n")
	writePackFile("contributions/commands/run-query.yaml",
		"id: acme/reviewer:run-query\ntitle: Run query\naction:\n  kind: mcp_tool\n  requirement: acme/reviewer:tracker\n  tool: query\n")
	writePackFile("contributions/commands/pick-item.yaml",
		"id: acme/reviewer:pick-item\ntitle: Pick item\ninteraction:\n  steps:\n    - id: pick\n      kind: choice\n      label: Item\n      source:\n        requirement: acme/reviewer:tracker\n        tool: query\naction:\n  kind: mcp_tool\n  requirement: acme/reviewer:tracker\n  tool: query\n")
	writePackFile("contributions/search-sources/issues.yaml",
		"id: acme/reviewer:issues\ntitle: Issues\nrequirement: acme/reviewer:tracker\ntool: query\nquery: {min_length: 1, max_results: 5}\nresult: {id: id, title: title}\n")

	f.contribSrv = contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
		d.External.MCP = contribMCPReg
	})
	contractfixture.StopBackgroundOnCleanup(t, f.contribSrv)
	root := configlayout.FindModuleRoot()
	boot := extpackstest.StockCatalog(t)
	f.contribSrv.Admin.SessionAdmin.Lifecycle.Sessions.SetEffectiveCatalogDeps(root, boot, nil)
	f.contribSrv.Admin.SessionAdmin.Lifecycle.Sessions.Catalog.SetCatalogViewCache(catalogview.NewCache(root, slog.Default()))

	sess := contractfixture.CreateSessionAtPathOnServer(t, f.contribSrv, dir, wire.SessionPostureBuild)
	frame, err := f.contribSrv.Admin.Extensions.Contributions.CaptureContributionFrame(t.Context(), sess.ProjectID, dir)
	testutil.FailErr(t, "capture contribution frame", err)

	f.projectID = sess.ProjectID
	f.sessionID = sess.ID
	f.frameRev = frame.Revision
	f.sessionCmdID = "acme/reviewer:run-query"
	f.choiceCmdID = "acme/reviewer:pick-item"
	f.searchSrcID = "acme/reviewer:issues"

	// 3. invokeProjectCommand: fails at ReceiptStore boundary with cause.
	f.projCmdSrv = contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) {
		d.Core.UserNotices = notices
	})
	contractfixture.StopBackgroundOnCleanup(t, f.projCmdSrv)
	f.projCmdSrv.Admin.Extensions.Execution.Runtime.Receipts = failingReceiptStore{hits: &f.projCmdHits, err: cause}
	p, err := projecttest.CreateWithRoot(t.Context(), f.projCmdSrv.Sources.Workspace.ProjectRegistry, dir)
	testutil.FailErr(t, "create projCmd project", err)
	f.projCmdProjectID = p.ID
	return f
}
