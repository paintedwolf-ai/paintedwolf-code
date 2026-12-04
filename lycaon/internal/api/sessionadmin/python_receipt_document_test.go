package sessionadmin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func newReceiptDocumentRouter(t *testing.T, store *db.Store, legacyStore *portablepython.FileReceiptStore) chi.Router {
	t.Helper()
	repos := sessionstore.NewSQL(store)
	rec := invocation.NewSQLRecorder(store)
	var pyEvidence PythonEvidenceReader
	if legacyStore != nil {
		pyEvidence = persistedPythonReceiptReader{store: legacyStore}
	}
	transcript := &Transcript{
		SessionStore:   repos.Sessions,
		Invocations:    rec,
		PythonEvidence: pyEvidence,
		PythonReceipts: pythonevidence.NewSQLReceiptStore(store),
		responses:      &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
	}
	r := chi.NewRouter()
	r.Get("/v1/sessions/{id}/program-receipt-document", transcript.HandleGetCommandReceiptDocument)
	r.Get("/v1/sessions/{id}/program-receipt-document/search", transcript.HandleSearchCommandReceiptDocument)
	r.Get("/v1/sessions/{id}/program-receipts/{program_id}", transcript.HandleGetCommandProgramReceipt)
	return r
}

func TestPythonReceiptDocumentA20OpenFromCardPageSearchAndReopen(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "store.db")
	store, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)

	projects := project.NewSQLRegistry(store)
	p, err := projecttest.CreateWithRoot(ctx, projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	repos := sessionstore.NewSQL(store)
	sess, err := repos.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create session", err)

	execID := uuid.NewString()
	revOut := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "out-hash"}
	receipt := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			CallID:          "call-a20",
			SessionID:       sess.ID,
			Actor:           "coordinator",
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: true,
			ExitCode:        0,
			StartedAt:       time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
			CompletedAt:     time.Date(2026, 12, 3, 12, 0, 2, 0, time.UTC),
		},
		Reads: []pythondocuments.DocumentReadRecord{
			{
				ExecutionID:           execID,
				OperationID:           "r1",
				Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "data/alpha-needle.csv"},
				Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "h1"},
				BytesDeliveredToGuest: 250,
			},
			{
				ExecutionID:           execID,
				OperationID:           "r2",
				Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "data/beta.csv"},
				Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "h2"},
				BytesDeliveredToGuest: 120,
			},
		},
		Publications: []pythondocuments.PublicationRecord{
			{
				ExecutionID:       execID,
				OperationID:       "p1",
				Operation:         "write",
				Target:            pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "out/report-needle.md"},
				CommittedRevision: &revOut,
				BytesWritten:      64,
			},
		},
		HTTPRecords: []pythonadmission.HTTPRecord{
			{
				ExecutionID: execID,
				OperationID: "h1",
				Method:      "GET",
				URL:         "https://api.example.com/status",
				Status:      200,
			},
		},
	}, pythonevidence.TestSecretScreener{})

	sqlStore := pythonevidence.NewSQLReceiptStore(store)
	testutil.FailErr(t, "save python receipt", sqlStore.SavePythonReceipt(ctx, receipt))

	// Open the receipt scope from the action card's Receipt link.
	zero := 0
	card := actioncard.ForResult(wire.ToolResult{
		Tool:            "python",
		ToolArgs:        map[string]any{"purpose": "Analyze CSVs", "code": "print('ok')"},
		CardFacts:       []wire.ActionFact{{Kind: wire.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
		PythonReceiptID: execID,
	}, nil)
	if card == nil {
		t.Fatal("expected python action card")
	}
	var receiptScope string
	for _, link := range card.Links {
		if link.Kind == "receipt" && len(link.Receipts) == 1 {
			receiptScope = link.Receipts[0].ProgramID
		}
	}
	if receiptScope != execID {
		t.Fatalf("card receipt link scope = %q, want %q (links=%+v)", receiptScope, execID, card.Links)
	}

	readAllAndSearch := func(router chi.Router) (string, []wire.CommandReceiptRow, []wire.CommandReceiptMatch) {
		var rows []wire.CommandReceiptRow
		var rev string
		for offset := 0; ; {
			q := url.Values{"scopes": {receiptScope}, "offset": {json.Number(string(rune('0' + offset))).String()}, "limit": {"2"}}
			if offset >= 10 {
				t.Fatalf("unexpected large offset %d", offset)
			}
			if rev != "" {
				q.Set("revision", rev)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/program-receipt-document?"+q.Encode(), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET receipt document status=%d body=%s", rec.Code, rec.Body.String())
			}
			var page wire.CommandReceiptDocumentPage
			testutil.FailErr(t, "decode page", json.Unmarshal(rec.Body.Bytes(), &page))
			if !page.Settled {
				t.Fatal("expected settled=true")
			}
			if rev == "" {
				rev = page.Revision
			} else if page.Revision != rev {
				t.Fatalf("revision changed across pages: %q vs %q", page.Revision, rev)
			}
			rows = append(rows, page.Rows...)
			if page.Complete {
				break
			}
			offset = page.EndOffset
		}

		var matches []wire.CommandReceiptMatch
		cursor := ""
		for {
			q := url.Values{"scopes": {receiptScope}, "revision": {rev}, "q": {"needle"}, "limit": {"1"}}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/program-receipt-document/search?"+q.Encode(), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET receipt search status=%d body=%s", rec.Code, rec.Body.String())
			}
			var sp wire.CommandReceiptSearchPage
			testutil.FailErr(t, "decode search page", json.Unmarshal(rec.Body.Bytes(), &sp))
			matches = append(matches, sp.Matches...)
			if sp.NextCursor == "" {
				break
			}
			cursor = sp.NextCursor
		}
		return rev, rows, matches
	}

	rev1, rows1, matches1 := readAllAndSearch(newReceiptDocumentRouter(t, store, nil))
	if len(rows1) != 5 { // 1 program + 2 reads + 1 change + 1 network
		t.Fatalf("rows1 = %d, want 5", len(rows1))
	}
	if len(matches1) != 2 {
		t.Fatalf("matches1 = %+v, want 2 matches for 'needle'", matches1)
	}
	testutil.FailErr(t, "close db before reopen", store.Close())

	// Reopen DB and repeat paging + search -> identical revision, rows, and matches.
	reopened, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db", err)
	defer func() { _ = reopened.Close() }()

	rev2, rows2, matches2 := readAllAndSearch(newReceiptDocumentRouter(t, reopened, nil))
	if rev2 != rev1 {
		t.Fatalf("revision after reopen = %q, want %q", rev2, rev1)
	}
	if len(rows2) != len(rows1) {
		t.Fatalf("rows after reopen = %d, want %d", len(rows2), len(rows1))
	}
	for i := range rows1 {
		if rows2[i] != rows1[i] {
			t.Fatalf("row[%d] mismatch after reopen:\ngot:  %+v\nwant: %+v", i, rows2[i], rows1[i])
		}
	}
	if len(matches2) != len(matches1) {
		t.Fatalf("matches after reopen = %+v, want %+v", matches2, matches1)
	}
}

func TestPythonReceiptDocumentA21AccessLegacyIDAndMixedScopeRefusal(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open db", err)
	defer func() { _ = store.Close() }()

	projects := project.NewSQLRegistry(store)
	p, err := projecttest.CreateWithRoot(ctx, projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	repos := sessionstore.NewSQL(store)
	parent, err := repos.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create parent session", err)
	otherSession, err := repos.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create other session", err)
	worker, err := repos.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implement"})
	testutil.FailErr(t, "create worker", err)
	sibling, err := repos.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: worker.AgentType})
	testutil.FailErr(t, "create sibling worker", err)

	execID := uuid.NewString()
	receipt := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			CallID:          "call-worker",
			SessionID:       worker.ID,
			Actor:           worker.AgentType,
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: true,
			StartedAt:       time.Now().UTC(),
			CompletedAt:     time.Now().UTC(),
		},
	}, pythonevidence.TestSecretScreener{})
	sqlStore := pythonevidence.NewSQLReceiptStore(store)
	testutil.FailErr(t, "save worker python receipt", sqlStore.SavePythonReceipt(ctx, receipt))

	// Legacy py-exec-... ID in FileReceiptStore.
	legacyStore, err := portablepython.NewFileReceiptStore(t.TempDir())
	testutil.FailErr(t, "create legacy file receipt store", err)
	legacyID := "py-exec-legacy-1234"
	testutil.FailErr(t, "persist legacy execution", legacyStore.PersistExecution(ctx, pythonevidence.ExecutionRecord{
		ExecutionID:     legacyID,
		CallID:          "call-legacy",
		SessionID:       worker.ID,
		Actor:           worker.AgentType,
		View:            string(wire.SourceWorkspaceKindProject),
		CleanCompletion: true,
	}))

	router := newReceiptDocumentRouter(t, store, legacyStore)

	// 1. Worker itself can open its receipt.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+worker.ID+"/program-receipt-document?scopes="+execID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("worker own receipt status=%d body=%s", rec.Code, rec.Body.String())
	}
	var ownPage wire.CommandReceiptDocumentPage
	testutil.FailErr(t, "decode own page", json.Unmarshal(rec.Body.Bytes(), &ownPage))

	// 2. Another session and sibling worker are refused (403 forbidden) on both document and search routes.
	for _, tc := range []struct {
		name      string
		sessionID string
	}{
		{"other session", otherSession.ID},
		{"sibling worker", sibling.ID},
		{"parent session", parent.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docRec := httptest.NewRecorder()
			router.ServeHTTP(docRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+tc.sessionID+"/program-receipt-document?scopes="+execID, nil))
			assertSessionRefusal(t, docRec, wire.ApiErrorCodeForbidden)

			searchRec := httptest.NewRecorder()
			router.ServeHTTP(searchRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+tc.sessionID+"/program-receipt-document/search?scopes="+execID+"&revision="+ownPage.Revision+"&q=python", nil))
			assertSessionRefusal(t, searchRec, wire.ApiErrorCodeForbidden)
		})
	}

	// 3. Old py-exec-... ID still works on the existing /program-receipts/{program_id} route.
	legacyRec := httptest.NewRecorder()
	router.ServeHTTP(legacyRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+worker.ID+"/program-receipts/"+legacyID, nil))
	if legacyRec.Code != http.StatusOK {
		t.Fatalf("legacy py-exec route status=%d body=%s", legacyRec.Code, legacyRec.Body.String())
	}
	var legacyPage wire.CommandProgramReceiptPage
	testutil.FailErr(t, "decode legacy receipt", json.Unmarshal(legacyRec.Body.Bytes(), &legacyPage))
	if legacyPage.Program.ID != legacyID || legacyPage.Program.State != "completed" {
		t.Fatalf("legacy program receipt = %+v, want id=%q state=completed", legacyPage.Program, legacyID)
	}

	// 4. Mixing Python and command scopes is refused as invalid scope on both document and search routes.
	cmdProgramID := uuid.NewString()
	mixedQuery := url.Values{"scopes": {execID, cmdProgramID}}.Encode()
	mixedDoc := httptest.NewRecorder()
	router.ServeHTTP(mixedDoc, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+worker.ID+"/program-receipt-document?"+mixedQuery, nil))
	assertSessionRefusal(t, mixedDoc, wire.ApiErrorCodeInvalidQuery)

	mixedSearch := httptest.NewRecorder()
	router.ServeHTTP(mixedSearch, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+worker.ID+"/program-receipt-document/search?"+mixedQuery+"&revision="+ownPage.Revision+"&q=python", nil))
	assertSessionRefusal(t, mixedSearch, wire.ApiErrorCodeInvalidQuery)

	// 5. Python scope with an activity_id is refused as invalid scope.
	activityScope := execID + ":" + uuid.NewString()
	actRec := httptest.NewRecorder()
	router.ServeHTTP(actRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+worker.ID+"/program-receipt-document?scopes="+url.QueryEscape(activityScope), nil))
	assertSessionRefusal(t, actRec, wire.ApiErrorCodeInvalidQuery)
}

type testLiteralScreener string

func (s testLiteralScreener) ScreenText(text string) (string, int) {
	secret := string(s)
	n := 0
	for {
		idx := indexOf(text, secret)
		if idx < 0 {
			break
		}
		text = text[:idx] + "[REDACTED]" + text[idx+len(secret):]
		n++
	}
	return text, n
}

func indexOf(s, sub string) int {
	if len(sub) == 0 {
		return -1
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestPythonReceiptDocumentSecretsAbsentFromAPIAndSearch(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open db", err)
	defer func() { _ = store.Close() }()

	projects := project.NewSQLRegistry(store)
	p, err := projecttest.CreateWithRoot(ctx, projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	repos := sessionstore.NewSQL(store)
	sess, err := repos.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create session", err)

	const secret = "SYNTH_API_SECRET_777888"
	execID := uuid.NewString()
	receipt := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			SessionID:       sess.ID,
			Actor:           "coordinator",
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: false,
			ExitCode:        1,
			Stop: &pythonruntime.TerminalStop{
				Code:             pythonruntime.StopEffectNotAllowed,
				Reason:           "blocked " + secret,
				ControlledHeader: "X-Secret: " + secret,
				Redirects:        httpevidence.RedirectHops{{Status: 307, URL: "https://example.test/start", Location: "https://example.test/next?token=" + secret}},
				LatchedAt:        time.Now().UTC(),
			},
			StartedAt:   time.Now().UTC(),
			CompletedAt: time.Now().UTC(),
		},
		Reads: []pythondocuments.DocumentReadRecord{
			{
				ExecutionID:           execID,
				OperationID:           "r1",
				Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "dir/" + secret + ".txt"},
				Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "h1"},
				BytesDeliveredToGuest: 12,
			},
		},
		HTTPRecords: []pythonadmission.HTTPRecord{
			{
				ExecutionID: execID,
				OperationID: "h1",
				Method:      "GET",
				URL:         "https://user:" + secret + "@api.example.com/secret/" + secret,
				Status:      200,
			},
		},
	}, testLiteralScreener(secret))

	sqlStore := pythonevidence.NewSQLReceiptStore(store)
	testutil.FailErr(t, "save screened receipt", sqlStore.SavePythonReceipt(ctx, receipt))

	router := newReceiptDocumentRouter(t, store, nil)
	docRec := httptest.NewRecorder()
	router.ServeHTTP(docRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/program-receipt-document?scopes="+execID, nil))
	if docRec.Code != http.StatusOK {
		t.Fatalf("GET document status=%d body=%s", docRec.Code, docRec.Body.String())
	}
	for _, forbidden := range []string{secret, "controlled_header", "redirects"} {
		if indexOf(docRec.Body.String(), forbidden) >= 0 {
			t.Fatalf("forbidden token %q leaked in receipt document API response: %s", forbidden, docRec.Body.String())
		}
	}
	if indexOf(docRec.Body.String(), string(pythonruntime.StopEffectNotAllowed)) < 0 {
		t.Fatalf("stop code missing from receipt document API response: %s", docRec.Body.String())
	}
	var page wire.CommandReceiptDocumentPage
	testutil.FailErr(t, "decode page", json.Unmarshal(docRec.Body.Bytes(), &page))

	searchRec := httptest.NewRecorder()
	router.ServeHTTP(searchRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/program-receipt-document/search?scopes="+execID+"&revision="+page.Revision+"&q="+secret, nil))
	if searchRec.Code != http.StatusOK {
		t.Fatalf("GET search status=%d body=%s", searchRec.Code, searchRec.Body.String())
	}
	var sp wire.CommandReceiptSearchPage
	testutil.FailErr(t, "decode search page", json.Unmarshal(searchRec.Body.Bytes(), &sp))
	if len(sp.Matches) != 0 {
		t.Fatalf("secret matched in receipt search API: %+v", sp.Matches)
	}
}
