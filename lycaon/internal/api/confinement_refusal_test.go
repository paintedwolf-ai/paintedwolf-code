package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

type confinementOpenAPISpec struct {
	Paths map[string]map[string]struct {
		OperationID string `yaml:"operationId"`
		Responses   map[string]struct {
			ErrorCodes []string `yaml:"x-error-codes"`
		} `yaml:"responses"`
	} `yaml:"paths"`
}

func loadConfinementDeclaredOperations(t *testing.T) map[string]generatedOperation {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	specPath := filepath.Join(filepath.Dir(file), "..", "..", "..", "docs", "openapi.yaml")
	raw, err := os.ReadFile(specPath)
	testutil.FailErr(t, "read bundled OpenAPI spec", err)
	var doc confinementOpenAPISpec
	testutil.FailErr(t, "parse bundled OpenAPI spec", yaml.Unmarshal(raw, &doc))

	byID := make(map[string]generatedOperation, len(allGeneratedOperations))
	for _, op := range allGeneratedOperations {
		byID[op.ID] = op
	}
	declared := map[string]generatedOperation{}
	for _, methods := range doc.Paths {
		for _, spec := range methods {
			if spec.OperationID == "" {
				continue
			}
			r503, has503 := spec.Responses["503"]
			if !has503 || !slices.Contains(r503.ErrorCodes, string(wire.ApiErrorCodeConfinementUnavailable)) {
				continue
			}
			op, exists := byID[spec.OperationID]
			if !exists {
				t.Fatalf("OpenAPI operation %q declaring confinement_unavailable is not in generated operations", spec.OperationID)
			}
			declared[spec.OperationID] = op
		}
	}
	if len(declared) == 0 {
		t.Fatal("no OpenAPI operations declared confinement_unavailable")
	}
	return declared
}

func TestConfinementDeclaredOperationsMapRefusalToTyped503(t *testing.T) {
	declared := loadConfinementDeclaredOperations(t)
	srv := NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{UserNotices: testUserNotices(t)}}), nil, TestAPIToken)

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

	// MCP sync classifies confinement refusal under its own typed sync code while
	// preserving ErrNotConfined through AdminError.Unwrap.
	if got := mcp.SyncFailureCode(baseCause); got != mcp.CodeConfinementUnavailable {
		t.Fatalf("mcp.SyncFailureCode = %q, want %q", got, mcp.CodeConfinementUnavailable)
	}
	mcpCause := mcp.AdminWrap(mcp.SyncFailureCode(baseCause), baseCause)

	invoke := map[string]func(w http.ResponseWriter, r *http.Request){
		// Document-core operations (editor-documents & editor-secrets) fall through to Responder.InternalError.
		"openEditorDocument":            func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"replaceEditorDocument":         func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"syncEditorDocument":            func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"submitEditorDocumentUpdate":    func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"discardEditorDocument":         func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"reloadEditorDocument":          func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"observeEditorDocument":         func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"saveEditorDocument":            func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"createEditorDocumentSnapshot":  func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"resolveEditorDocumentConflict": func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"revertEditorDocumentChange":    func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"previewEditorSecretMark":       func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"markEditorSecret":              func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		// Session rewind & file briefings route through ConfinementError / InternalError.
		"previewSessionRewind": func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"rewindSession":        func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"getFileBriefing":      func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		"requestFileBriefing":  func(w http.ResponseWriter, r *http.Request) { srv.responses.InternalError(w, r, baseCause) },
		// Attachment upload & prompt admission unwrap browser RejectError through WriteAttachmentError.
		"uploadAttachment": func(w http.ResponseWriter, r *http.Request) { srv.Admin.Prompt.Submission.WriteAttachmentError(w, r, browserCause) },
		"sendPrompt":       func(w http.ResponseWriter, r *http.Request) { srv.Admin.Prompt.Submission.WriteAttachmentError(w, r, browserCause) },
		// MCP tool listing & extension contribution calls unwrap ErrNotConfined through ConfinementError.
		"listMcpProviderTools":       func(w http.ResponseWriter, r *http.Request) { srv.responses.ConfinementError(w, r, mcpCause) },
		"invokeProjectCommand":       func(w http.ResponseWriter, r *http.Request) { srv.responses.ConfinementError(w, r, mcpCause) },
		"invokeSessionCommand":       func(w http.ResponseWriter, r *http.Request) { srv.responses.ConfinementError(w, r, mcpCause) },
		"resolveContributionChoices": func(w http.ResponseWriter, r *http.Request) { srv.responses.ConfinementError(w, r, mcpCause) },
		"searchContributionSource":   func(w http.ResponseWriter, r *http.Request) { srv.responses.ConfinementError(w, r, mcpCause) },
	}

	opIDs := make([]string, 0, len(declared))
	for id := range declared {
		opIDs = append(opIDs, id)
	}
	sort.Strings(opIDs)

	for _, id := range opIDs {
		run, ok := invoke[id]
		if !ok {
			t.Errorf("OpenAPI operation %q declares confinement_unavailable but has no behavioral test case", id)
			continue
		}
		op := declared[id]
		t.Run(id, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(op.Method, op.Path, nil)
			run(rec, req)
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
		})
	}
	for id := range invoke {
		if _, ok := declared[id]; !ok {
			t.Errorf("test case %q no longer declares confinement_unavailable in OpenAPI", id)
		}
	}
}
