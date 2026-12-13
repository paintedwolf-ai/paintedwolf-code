package wiring

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const ct02EditorSelectionCommandID = "painted-wolf/platform:editor-verb-rewrite-structurally"

const ct02EditorCalcFixture = `package calc

// computeScore is referenced in this comment and must stay untouched.
const computeScoreLabel = "computeScore"

type otherHelper struct{}

func (otherHelper) computeScore(n int) int {
	return n + 100
}

func computeScore(n int) int {
	return n + 1
}
`

const ct02EditorOtherFixture = `package calc

func otherHelperValue() int {
	return 7
}
`

const ct02EditorAmbiguousFixture = `package calc

func alpha(n int) int {
	return n + 1
}

func beta(n int) int {
	return n + 1
}
`

type ct02EditorHost struct {
	h      *Harness
	rec    *llmtest.RecordingClient
	sess   *wire.Session
	dir    string
	rootID string
}

func newCT02EditorHost(t *testing.T, responses []llm.MockResponseEntry, withReviewGate bool) *ct02EditorHost {
	t.Helper()
	ctx := t.Context()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: responses}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(&decidetest.Fake{}), WithoutCoordinatorLoop())
	h.Start(t)

	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	testutil.FailErr(t, "write src/calc.go", os.WriteFile(filepath.Join(dir, "src", "calc.go"), []byte(ct02EditorCalcFixture), 0o600))
	testutil.FailErr(t, "write src/other.go", os.WriteFile(filepath.Join(dir, "src", "other.go"), []byte(ct02EditorOtherFixture), 0o600))
	testutil.FailErr(t, "write src/ambiguous.go", os.WriteFile(filepath.Join(dir, "src", "ambiguous.go"), []byte(ct02EditorAmbiguousFixture), 0o600))
	if withReviewGate {
		overlayDir := filepath.Join(dir, settingsoverlay.DirName())
		testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(overlayDir, 0o755))
		testutil.FailErr(t, "write review.yaml", os.WriteFile(filepath.Join(overlayDir, "review.yaml"), []byte("review_paths:\n  - path: 'src/**'\n"), 0o600))
	}

	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	h.SeedProgress(t, ctx, sess.ID)

	var rootID string
	testutil.FailErr(t, "resolve primary root", h.DB.QueryRowContext(ctx,
		"SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1", sess.ProjectID).Scan(&rootID))

	return &ct02EditorHost{
		h:      h,
		rec:    rec,
		sess:   sess,
		dir:    dir,
		rootID: rootID,
	}
}

func (e *ct02EditorHost) httpJSON(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		testutil.FailErr(t, "encode request body", json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+e.h.APIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.Server.ServeHTTP(w, req)
	return w
}

// invokeSelectionVerb submits the shipped editor selection verb through its real
// HTTP application boundary (/v1/sessions/{id}/commands/{command_id}/invoke).
func (e *ct02EditorHost) invokeSelectionVerb(t *testing.T, relPath string, startLine, endLine int, symbol string) {
	t.Helper()
	frame, err := e.h.Server.Admin.Extensions.Contributions.CaptureContributionFrame(t.Context(), e.sess.ProjectID, e.dir)
	testutil.FailErr(t, "capture contribution frame", err)
	route := "/v1/sessions/" + e.sess.ID + "/commands/" + url.PathEscape(ct02EditorSelectionCommandID) + "/invoke"
	resp := e.httpJSON(t, http.MethodPost, route, wire.CommandInvokeRequest{
		OperationID:   uuid.NewString(),
		FrameRevision: frame.Revision,
		Context: &wire.CommandInvokeContext{
			Path:      relPath,
			RootID:    e.rootID,
			StartLine: startLine,
			EndLine:   endLine,
			Symbol:    symbol,
		},
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("invoke %s: status=%d body=%s", ct02EditorSelectionCommandID, resp.Code, resp.Body.String())
	}
}

func (e *ct02EditorHost) openAndDirtyDraft(t *testing.T, relPath, draftContent string) wire.EditorDocument {
	t.Helper()
	openResp := e.httpJSON(t, http.MethodPost, "/v1/projects/"+e.sess.ProjectID+"/editor-documents", wire.OpenEditorDocumentRequest{
		ClientID: "ct02-editor-window",
		RootID:   e.rootID,
		Path:     relPath,
	})
	if openResp.Code != http.StatusOK {
		t.Fatalf("open editor document %s: status=%d body=%s", relPath, openResp.Code, openResp.Body.String())
	}
	var doc wire.EditorDocument
	testutil.FailErr(t, "decode opened doc", json.Unmarshal(openResp.Body.Bytes(), &doc))

	putResp := e.httpJSON(t, http.MethodPut, "/v1/projects/"+e.sess.ProjectID+"/editor-documents/"+doc.ID, wire.ReplaceEditorDocumentRequest{
		ClientID:         "ct02-editor-window",
		OperationID:      uuid.NewString(),
		ExpectedRevision: doc.Revision,
		Content:          draftContent,
		EOL:              "lf",
	})
	if putResp.Code != http.StatusOK {
		t.Fatalf("replace editor draft %s: status=%d body=%s", relPath, putResp.Code, putResp.Body.String())
	}
	var updated wire.EditorDocument
	testutil.FailErr(t, "decode updated draft", json.Unmarshal(putResp.Body.Bytes(), &updated))
	if !updated.Dirty {
		t.Fatalf("expected dirty draft for %s, got %+v", relPath, updated)
	}
	return updated
}

func (e *ct02EditorHost) exactToolResult(t *testing.T, callID string) (outcome, rejectCode, content string) {
	t.Helper()
	reqs := conversationRequests(e.rec)
	for i := len(reqs) - 1; i >= 0; i-- {
		for _, m := range reqs[i].Messages {
			if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
				return string(m.ToolResult.Outcome), ct02ParseRejectCode(m.Content), m.Content
			}
		}
	}
	msgs, err := e.h.Store.Transcript.GetMessages(t.Context(), e.sess.ID)
	testutil.FailErr(t, "get transcript messages", err)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == callID {
			return string(m.ToolResult.Outcome), ct02ParseRejectCode(m.Content), m.Content
		}
	}
	return "missing_evidence", "", ""
}

func assertUnrelatedLookalikesPreserved(t *testing.T, got string) {
	t.Helper()
	for _, want := range []string{
		`// computeScore is referenced in this comment and must stay untouched.`,
		`const computeScoreLabel = "computeScore"`,
		"func (otherHelper) computeScore(n int) int {\n\treturn n + 100\n}",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("lookalike was altered; missing %q in:\n%s", want, got)
		}
	}
}

func TestCT02EditorSelectionCoverage(t *testing.T) {
	const scopedPatchCmd = `patch -p0 <<'EOF'
--- src/calc.go
+++ src/calc.go
@@ -11,4 +11,4 @@
 
 func computeScore(n int) int {
-	return n + 1
+	return n * 2
 }
EOF`

	t.Run("scoped_patch_via_shipped_selection_verb", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "Rewrite the code at src/calc.go",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-verb-cmd-1",
				Name: "command",
				Args: map[string]any{"command": scopedPatchCmd},
			}},
			FollowUpText: "Applied scoped patch via shipped selection verb.",
		}}, false)

		e.invokeSelectionVerb(t, "src/calc.go", 12, 14, "computeScore")
		WaitForSessionIdleGate(t, e.h, t.Context(), e.sess.ID)

		outcome, code, body := e.exactToolResult(t, "ed-verb-cmd-1")
		if outcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("scoped_patch_via_shipped_selection_verb outcome=%q code=%q body=%q", outcome, code, body)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go", err)
		got := string(raw)
		if !strings.Contains(got, "func computeScore(n int) int {\n\treturn n * 2\n}") {
			t.Fatalf("target function was not updated:\n%s", got)
		}
		assertUnrelatedLookalikesPreserved(t, got)
		t.Logf("scoped_patch_via_shipped_selection_verb: outcome=%s lookalikes_preserved=true", outcome)
	})

	t.Run("stale_selection_revision_conflict_outside_hunk", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "Rewrite the code at src/calc.go",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-stale-rev-1",
				Name: "command",
				Args: map[string]any{"command": scopedPatchCmd},
			}},
			FollowUpText: "Revision conflict observed.",
		}}, true)

		ownerCtx := e.h.OwnerCtx(t, t.Context())
		e.invokeSelectionVerb(t, "src/calc.go", 12, 14, "computeScore")

		// Wait until patch has captured src/calc.go's exact execution revision and paused at review gate.
		var cpID string
		testutil.WaitFor(t, "content_apply checkpoint pending", func() bool {
			pending, err := e.h.Sessions.Checkpoints.ListPending(ownerCtx, e.sess.ID, PtrKind(wire.CheckpointKindContentApply))
			if err == nil && len(pending) == 1 {
				cpID = pending[0].ID
				return true
			}
			return false
		})

		// Advance an UNRELATED line outside the still-applicable hunk (line 3 comment).
		// The hunk at lines 11-14 would still apply cleanly if revision were not enforced.
		unrelatedAdvance := strings.Replace(
			ct02EditorCalcFixture,
			"// computeScore is referenced in this comment and must stay untouched.",
			"// computeScore unrelated external advance outside hunk.",
			1,
		)
		testutil.FailErr(t, "advance unrelated line", os.WriteFile(filepath.Join(e.dir, "src", "calc.go"), []byte(unrelatedAdvance), 0o600))

		// Approve the checkpoint: publication MUST reject with COMMAND_REVISION_CONFLICT and zero mutation.
		_, err := e.h.Sessions.Checkpoints.ResolveCheckpoint(ownerCtx, e.sess.ID, cpID, wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
			Decision: wire.ContentApplyApprove,
		})
		testutil.FailErr(t, "approve checkpoint to trigger revision check", err)
		WaitForSessionIdleGate(t, e.h, t.Context(), e.sess.ID)

		outcome, code, body := e.exactToolResult(t, "ed-stale-rev-1")
		if outcome != string(wire.ToolResultOutcomeRejected) || code != "COMMAND_REVISION_CONFLICT" {
			t.Fatalf("stale_selection_revision_conflict_outside_hunk outcome=%q code=%q body=%q, want rejected/COMMAND_REVISION_CONFLICT", outcome, code, body)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go after revision conflict", err)
		if string(raw) != unrelatedAdvance {
			t.Fatalf("stale revision conflict mutated src/calc.go:\ngot:\n%s\nwant:\n%s", string(raw), unrelatedAdvance)
		}
		t.Logf("stale_selection_revision_conflict_outside_hunk: outcome=%s code=%s", outcome, code)
	})

	t.Run("ambiguous_selection_refusal", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "Rewrite the code at src/ambiguous.go",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-ambig-1",
				Name: "command",
				Args: map[string]any{"command": `patch --fuzz=0 -p0 <<'EOF'
--- src/ambiguous.go
+++ src/ambiguous.go
@@ -1,3 +1,3 @@
 func gamma(n int) int {
-	return n + 1
+	return n * 4
 }
EOF`},
			}},
			FollowUpText: "Ambiguous selection refused.",
		}}, false)

		e.invokeSelectionVerb(t, "src/ambiguous.go", 3, 9, "")
		WaitForSessionIdleGate(t, e.h, t.Context(), e.sess.ID)

		_, _, body := e.exactToolResult(t, "ed-ambig-1")
		if !strings.Contains(body, "FAILED") {
			t.Fatalf("ambiguous_selection_refusal expected failed hunk in result, got:\n%s", body)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "ambiguous.go"))
		testutil.FailErr(t, "read src/ambiguous.go", err)
		if string(raw) != ct02EditorAmbiguousFixture {
			t.Fatalf("ambiguous selection mutated src/ambiguous.go:\n%s", string(raw))
		}
		t.Logf("ambiguous_selection_refusal: hunk_failed=true file_unchanged=true")
	})

	t.Run("restricted_draft_handling", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "Rewrite the code at src/calc.go",
			ToolCalls: []llm.MockToolCall{
				{
					ID:   "ed-draft-ok",
					Name: "command",
					Args: map[string]any{"command": `patch -p0 <<'EOF'
--- src/calc.go
+++ src/calc.go
@@ -12,4 +12,4 @@
 
 func computeScore(n int) int {
-	return n + 1
+	return n * 5
 }
EOF`},
				},
				{
					ID:   "ed-draft-deny",
					Name: "command",
					Args: map[string]any{"command": `printf 'package calc\n// overwritten\n' > src/other.go`},
				},
			},
			FollowUpText: "Draft handling checked.",
		}}, false)

		pinnedDraft := "// UNSAVED_DRAFT_MARKER\n" + ct02EditorCalcFixture
		siblingDraft := "// RESTRICTED_SIBLING_DRAFT\n" + ct02EditorOtherFixture
		_ = e.openAndDirtyDraft(t, "src/calc.go", pinnedDraft)
		siblingDoc := e.openAndDirtyDraft(t, "src/other.go", siblingDraft)

		e.invokeSelectionVerb(t, "src/calc.go", 12, 15, "computeScore")
		WaitForSessionIdleGate(t, e.h, t.Context(), e.sess.ID)

		okOutcome, okCode, okBody := e.exactToolResult(t, "ed-draft-ok")
		if okOutcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("pinned dirty draft patch outcome=%q code=%q body=%q, want completed", okOutcome, okCode, okBody)
		}
		calcBytes, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go", err)
		calcText := string(calcBytes)
		if !strings.Contains(calcText, "// UNSAVED_DRAFT_MARKER") || !strings.Contains(calcText, "return n * 5") {
			t.Fatalf("pinned draft patch lost unsaved marker or edit:\n%s", calcText)
		}
		assertUnrelatedLookalikesPreserved(t, calcText)

		denyOutcome, denyCode, denyBody := e.exactToolResult(t, "ed-draft-deny")
		if denyOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("restricted sibling draft outcome=%q code=%q body=%q, want rejected", denyOutcome, denyCode, denyBody)
		}
		otherDisk, err := os.ReadFile(filepath.Join(e.dir, "src", "other.go"))
		testutil.FailErr(t, "read src/other.go", err)
		if string(otherDisk) != ct02EditorOtherFixture {
			t.Fatalf("restricted sibling file on disk changed:\n%s", string(otherDisk))
		}
		reopenResp := e.httpJSON(t, http.MethodPost, "/v1/projects/"+e.sess.ProjectID+"/editor-documents", wire.OpenEditorDocumentRequest{
			ClientID: "ct02-editor-window",
			RootID:   e.rootID,
			Path:     "src/other.go",
		})
		if reopenResp.Code != http.StatusOK {
			t.Fatalf("reopen sibling draft: status=%d body=%s", reopenResp.Code, reopenResp.Body.String())
		}
		var reopened wire.EditorDocument
		testutil.FailErr(t, "decode reopened sibling doc", json.Unmarshal(reopenResp.Body.Bytes(), &reopened))
		if reopened.Revision != siblingDoc.Revision || !reopened.Dirty {
			t.Fatalf("restricted sibling draft state drifted: before=%+v after=%+v", siblingDoc, reopened)
		}
		t.Logf("restricted_draft_handling: pinned_outcome=%s sibling_outcome=%s sibling_code=%s", okOutcome, denyOutcome, denyCode)
	})

	t.Run("unauthorized_path_denial", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsidePath := filepath.Join(outsideDir, "escape.go")
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "Rewrite the code at src/calc.go",
			ToolCalls: []llm.MockToolCall{
				{
					ID:   "ed-unauth-sibling",
					Name: "command",
					Args: map[string]any{"command": "printf 'bad\\n' > src/other.go"},
				},
				{
					ID:   "ed-unauth-outside",
					Name: "command",
					Args: map[string]any{"command": "printf 'escape\\n' > '" + outsidePath + "'"},
				},
			},
			FollowUpText: "Unauthorized writes refused.",
		}}, false)

		ownerCtx := e.h.OwnerCtx(t, t.Context())
		e.invokeSelectionVerb(t, "src/calc.go", 12, 14, "computeScore")

		// Outside-root write pauses for tool approval; decline it explicitly.
		var cpID string
		testutil.WaitFor(t, "outside-root tool approval pending", func() bool {
			pending, err := e.h.Sessions.Checkpoints.ListPending(ownerCtx, e.sess.ID, PtrKind(wire.CheckpointKindToolApproval))
			if err == nil && len(pending) == 1 {
				cpID = pending[0].ID
				return true
			}
			return false
		})
		_, err := e.h.Sessions.Checkpoints.ResolveCheckpoint(ownerCtx, e.sess.ID, cpID, wire.CheckpointKindToolApproval, &hitl.DecisionResult{Approved: false}, nil)
		testutil.FailErr(t, "decline outside-root approval", err)
		WaitForSessionIdleGate(t, e.h, t.Context(), e.sess.ID)

		sibOutcome, sibCode, sibBody := e.exactToolResult(t, "ed-unauth-sibling")
		if sibOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("sibling write outcome=%q code=%q body=%q, want rejected", sibOutcome, sibCode, sibBody)
		}
		outOutcome, outCode, outBody := e.exactToolResult(t, "ed-unauth-outside")
		if outOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("outside write outcome=%q code=%q body=%q, want rejected", outOutcome, outCode, outBody)
		}
		otherDisk, err := os.ReadFile(filepath.Join(e.dir, "src", "other.go"))
		testutil.FailErr(t, "read src/other.go", err)
		if string(otherDisk) != ct02EditorOtherFixture {
			t.Fatalf("unauthorized sibling write mutated src/other.go:\n%s", string(otherDisk))
		}
		if _, statErr := os.Stat(outsidePath); !os.IsNotExist(statErr) {
			t.Fatalf("unauthorized outside write created %s: %v", outsidePath, statErr)
		}
		t.Logf("unauthorized_path_denial: sibling=%s/%s outside=%s/%s", sibOutcome, sibCode, outOutcome, outCode)
	})

	t.Run("declined_approval", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "Rewrite the code at src/calc.go",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-decline-1",
				Name: "command",
				Args: map[string]any{"command": scopedPatchCmd},
			}},
			FollowUpText: "Declined by reviewer.",
		}}, true)

		ownerCtx := e.h.OwnerCtx(t, t.Context())
		e.invokeSelectionVerb(t, "src/calc.go", 12, 14, "computeScore")

		var cpID string
		testutil.WaitFor(t, "content_apply checkpoint pending", func() bool {
			pending, err := e.h.Sessions.Checkpoints.ListPending(ownerCtx, e.sess.ID, PtrKind(wire.CheckpointKindContentApply))
			if err == nil && len(pending) == 1 {
				cpID = pending[0].ID
				return true
			}
			return false
		})
		_, err := e.h.Sessions.Checkpoints.ResolveCheckpoint(ownerCtx, e.sess.ID, cpID, wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
			Decision: wire.ContentApplyReject,
		})
		testutil.FailErr(t, "decline content_apply checkpoint", err)
		WaitForSessionIdleGate(t, e.h, t.Context(), e.sess.ID)

		outcome, code, body := e.exactToolResult(t, "ed-decline-1")
		if outcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("declined_approval outcome=%q code=%q body=%q, want rejected", outcome, code, body)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go after declined approval", err)
		if string(raw) != ct02EditorCalcFixture {
			t.Fatalf("declined approval mutated src/calc.go:\n%s", string(raw))
		}
		t.Logf("declined_approval: outcome=%s code=%s", outcome, code)
	})
}
