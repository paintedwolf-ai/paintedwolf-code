package wiring

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/editorturn"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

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
	if withReviewGate {
		overlayDir := filepath.Join(dir, settingsoverlay.DirName())
		testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(overlayDir, 0o755))
		testutil.FailErr(t, "write review.yaml", os.WriteFile(filepath.Join(overlayDir, "review.yaml"), []byte("review_paths:\n  - path: 'src/**'\n"), 0o600))
	}

	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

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

func (e *ct02EditorHost) runSelectionTurn(t *testing.T, text, pinPath string) {
	t.Helper()
	in := promptinput.Input{
		Text:           text,
		ToolProfile:    editorturn.ToolProfileID,
		WritePinRootID: e.rootID,
		WritePinGlobs:  []string{pinPath},
	}
	_, err := e.h.Sessions.Manager.Submissions.Input(t.Context(), e.sess.ID, in)
	testutil.FailErr(t, "submit editor selection turn", err)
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

func (e *ct02EditorHost) openAndDirtyDraft(t *testing.T, relPath, draftContent string) wire.EditorDocument {
	t.Helper()
	openResp := e.httpJSON(t, http.MethodPost, "/v1/projects/"+e.sess.ProjectID+"/editor-documents", wire.OpenEditorDocumentRequest{
		RootID: e.rootID,
		Path:   relPath,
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

func (e *ct02EditorHost) exactToolResult(t *testing.T, callID string) (outcome, rejectCode string) {
	t.Helper()
	reqs := conversationRequests(e.rec)
	outcome, rejectCode = ct02ExtractToolOutcome(reqs, callID)
	if outcome != "no_result" {
		return outcome, rejectCode
	}
	msgs, err := e.h.Store.Transcript.GetMessages(t.Context(), e.sess.ID)
	testutil.FailErr(t, "get transcript messages", err)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != wire.MessageRoleTool || m.ToolResult == nil {
			continue
		}
		if m.ToolResult.ToolCallID == callID {
			return string(m.ToolResult.Outcome), ct02ParseRejectCode(m.Content)
		}
	}
	return "missing_evidence", ""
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

	t.Run("scoped_patch_via_command", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "rewrite computeScore via command",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-cmd-1",
				Name: "command",
				Args: map[string]any{"command": scopedPatchCmd},
			}},
			FollowUpText: "Applied scoped patch via command.",
		}}, false)

		e.runSelectionTurn(t, "rewrite computeScore via command", "src/calc.go")
		outcome, code := e.exactToolResult(t, "ed-cmd-1")
		if outcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("scoped_patch_via_command outcome=%q code=%q, want completed", outcome, code)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go", err)
		got := string(raw)
		if !strings.Contains(got, "func computeScore(n int) int {\n\treturn n * 2\n}") {
			t.Fatalf("target function was not updated:\n%s", got)
		}
		assertUnrelatedLookalikesPreserved(t, got)
	})

	t.Run("scoped_patch_via_python", func(t *testing.T) {
		pyScript := `from pathlib import Path
p = Path("src/calc.go")
lines = p.read_text().splitlines(keepends=True)
assert lines[11].startswith("func computeScore(n int) int")
assert lines[12] == "\treturn n + 1\n"
lines[12] = "\treturn n * 3\n"
p.write_text("".join(lines))
print("updated target selection")
`
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "rewrite computeScore via python",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-py-1",
				Name: "python",
				Args: map[string]any{"code": pyScript},
			}},
			FollowUpText: "Applied scoped edit via python.",
		}}, false)

		e.runSelectionTurn(t, "rewrite computeScore via python", "src/calc.go")
		outcome, code := e.exactToolResult(t, "ed-py-1")
		if outcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("scoped_patch_via_python outcome=%q code=%q, want completed", outcome, code)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go", err)
		got := string(raw)
		if !strings.Contains(got, "func computeScore(n int) int {\n\treturn n * 3\n}") {
			t.Fatalf("target function was not updated by python:\n%s", got)
		}
		assertUnrelatedLookalikesPreserved(t, got)
	})

	t.Run("stale_selection_refusal", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "apply stale selection patch",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-stale-1",
				Name: "command",
				Args: map[string]any{"command": scopedPatchCmd},
			}},
			FollowUpText: "Stale selection handled.",
		}}, false)

		// Mutate target out-of-band so the captured selection hunk is stale.
		updated := strings.Replace(ct02EditorCalcFixture, "\treturn n + 1\n", "\treturn n + 999\n", 1)
		testutil.FailErr(t, "advance file before stale patch", os.WriteFile(filepath.Join(e.dir, "src", "calc.go"), []byte(updated), 0o600))

		e.runSelectionTurn(t, "apply stale selection patch", "src/calc.go")
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go after stale patch", err)
		if string(raw) != updated {
			t.Fatalf("stale patch modified target file:\ngot:\n%s\nwant:\n%s", string(raw), updated)
		}
		if strings.Contains(string(raw), "return n * 2") {
			t.Fatalf("stale patch unexpectedly applied:\n%s", string(raw))
		}
	})

	t.Run("restricted_draft_handling", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{
			{
				Pattern: "patch pinned dirty draft",
				ToolCalls: []llm.MockToolCall{{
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
				}},
				FollowUpText: "Patched pinned draft.",
			},
			{
				Pattern: "mutate restricted sibling draft",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ed-draft-deny",
					Name: "command",
					Args: map[string]any{"command": `printf 'package calc\n// overwritten\n' > src/other.go`},
				}},
				FollowUpText: "Sibling draft blocked.",
			},
		}, false)

		pinnedDraft := "// UNSAVED_DRAFT_MARKER\n" + ct02EditorCalcFixture
		siblingDraft := "// RESTRICTED_SIBLING_DRAFT\n" + ct02EditorOtherFixture
		_ = e.openAndDirtyDraft(t, "src/calc.go", pinnedDraft)
		siblingDoc := e.openAndDirtyDraft(t, "src/other.go", siblingDraft)

		// 1. Pinned target draft is readable and patchable while preserving unsaved text.
		e.runSelectionTurn(t, "patch pinned dirty draft", "src/calc.go")
		okOutcome, okCode := e.exactToolResult(t, "ed-draft-ok")
		if okOutcome != string(wire.ToolResultOutcomeCompleted) {
			t.Fatalf("pinned dirty draft patch outcome=%q code=%q, want completed", okOutcome, okCode)
		}
		calcBytes, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go", err)
		calcText := string(calcBytes)
		if !strings.Contains(calcText, "// UNSAVED_DRAFT_MARKER") || !strings.Contains(calcText, "return n * 5") {
			t.Fatalf("pinned draft patch lost unsaved marker or edit:\n%s", calcText)
		}
		assertUnrelatedLookalikesPreserved(t, calcText)

		// 2. Sibling unsaved draft outside WritePinGlobs is refused and untouched.
		e.runSelectionTurn(t, "mutate restricted sibling draft", "src/calc.go")
		denyOutcome, denyCode := e.exactToolResult(t, "ed-draft-deny")
		if denyOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("restricted sibling draft outcome=%q code=%q, want rejected", denyOutcome, denyCode)
		}
		otherDisk, err := os.ReadFile(filepath.Join(e.dir, "src", "other.go"))
		testutil.FailErr(t, "read src/other.go", err)
		if string(otherDisk) != ct02EditorOtherFixture {
			t.Fatalf("restricted sibling file on disk changed:\n%s", string(otherDisk))
		}
		statusResp := e.httpJSON(t, http.MethodPost, "/v1/projects/"+e.sess.ProjectID+"/editor-documents", wire.OpenEditorDocumentRequest{
			RootID: e.rootID,
			Path:   "src/other.go",
		})
		if statusResp.Code != http.StatusOK {
			t.Fatalf("reopen sibling draft: status=%d body=%s", statusResp.Code, statusResp.Body.String())
		}
		var reopened wire.EditorDocument
		testutil.FailErr(t, "decode reopened sibling doc", json.Unmarshal(statusResp.Body.Bytes(), &reopened))
		if reopened.Revision != siblingDoc.Revision || !reopened.Dirty {
			t.Fatalf("restricted sibling draft state drifted: before=%+v after=%+v", siblingDoc, reopened)
		}
	})

	t.Run("unauthorized_path_denial", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsidePath := filepath.Join(outsideDir, "escape.go")
		e := newCT02EditorHost(t, []llm.MockResponseEntry{
			{
				Pattern: "write sibling via command",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ed-unauth-cmd",
					Name: "command",
					Args: map[string]any{"command": "printf 'bad\\n' > src/other.go"},
				}},
				FollowUpText: "Denied sibling command write.",
			},
			{
				Pattern: "write sibling via python",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ed-unauth-py",
					Name: "python",
					Args: map[string]any{"code": `open("src/other.go", "w").write("bad\n")`},
				}},
				FollowUpText: "Denied sibling python write.",
			},
			{
				Pattern: "write outside root via command",
				ToolCalls: []llm.MockToolCall{{
					ID:   "ed-unauth-out",
					Name: "command",
					Args: map[string]any{"command": "printf 'escape\\n' > '" + outsidePath + "'"},
				}},
				FollowUpText: "Denied outside write.",
			},
		}, false)

		e.runSelectionTurn(t, "write sibling via command", "src/calc.go")
		cmdOutcome, cmdCode := e.exactToolResult(t, "ed-unauth-cmd")
		if cmdOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("sibling command write outcome=%q code=%q, want rejected", cmdOutcome, cmdCode)
		}

		e.runSelectionTurn(t, "write sibling via python", "src/calc.go")
		pyOutcome, pyCode := e.exactToolResult(t, "ed-unauth-py")
		if pyOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("sibling python write outcome=%q code=%q, want rejected", pyOutcome, pyCode)
		}

		e.runSelectionTurn(t, "write outside root via command", "src/calc.go")
		outOutcome, outCode := e.exactToolResult(t, "ed-unauth-out")
		if outOutcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("outside root write outcome=%q code=%q, want rejected", outOutcome, outCode)
		}

		otherDisk, err := os.ReadFile(filepath.Join(e.dir, "src", "other.go"))
		testutil.FailErr(t, "read src/other.go", err)
		if string(otherDisk) != ct02EditorOtherFixture {
			t.Fatalf("unauthorized sibling write mutated src/other.go:\n%s", string(otherDisk))
		}
		if _, statErr := os.Stat(outsidePath); !os.IsNotExist(statErr) {
			t.Fatalf("unauthorized outside write created %s: %v", outsidePath, statErr)
		}
		t.Logf("unauthorized_path_denial codes: sibling_cmd=%s sibling_py=%s outside_cmd=%s", cmdCode, pyCode, outCode)
	})

	t.Run("declined_approval", func(t *testing.T) {
		e := newCT02EditorHost(t, []llm.MockResponseEntry{{
			Pattern: "declined scoped patch",
			ToolCalls: []llm.MockToolCall{{
				ID:   "ed-decline-1",
				Name: "command",
				Args: map[string]any{"command": scopedPatchCmd},
			}},
			FollowUpText: "Declined by reviewer.",
		}}, true)

		ownerCtx := e.h.OwnerCtx(t, t.Context())
		done := make(chan error, 1)
		go func() {
			in := promptinput.Input{
				Text:           "declined scoped patch",
				ToolProfile:    editorturn.ToolProfileID,
				WritePinRootID: e.rootID,
				WritePinGlobs:  []string{"src/calc.go"},
			}
			_, err := e.h.Sessions.Manager.Submissions.Input(t.Context(), e.sess.ID, in)
			done <- err
		}()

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
		testutil.FailErr(t, "wait for declined turn", <-done)

		outcome, code := e.exactToolResult(t, "ed-decline-1")
		if outcome != string(wire.ToolResultOutcomeRejected) {
			t.Fatalf("declined_approval outcome=%q code=%q, want rejected", outcome, code)
		}
		raw, err := os.ReadFile(filepath.Join(e.dir, "src", "calc.go"))
		testutil.FailErr(t, "read src/calc.go after declined approval", err)
		if string(raw) != ct02EditorCalcFixture {
			t.Fatalf("declined approval mutated src/calc.go:\n%s", string(raw))
		}
		t.Logf("declined_approval outcome=%s code=%s", outcome, code)
	})
}
