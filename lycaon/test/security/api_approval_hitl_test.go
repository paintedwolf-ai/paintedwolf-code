package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type approvalHITLHarness struct {
	ctx           context.Context
	ownerCtx      context.Context
	store         *sessionstore.Repositories
	projectDir    string
	mgr           *session.Host
	checkpointMgr hitl.CheckpointManager
	hub           *events.MemoryHub
	srv           *api.Server
	sess          *wire.Session
}

// forceWriteAsk makes contained writes require a checkpoint.
func forceWriteAsk(t *testing.T, projectDir string) {
	t.Helper()
	overlayDir := filepath.Join(projectDir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir approval overlay", os.MkdirAll(overlayDir, 0o700))
	const overlay = "rules:\n  - category: tool\n    pattern: write\n    effect: ask\n"
	testutil.FailErr(t, "write approval overlay",
		os.WriteFile(filepath.Join(overlayDir, "approvals.yaml"), []byte(overlay), 0o600))
}

func newApprovalHITLHarness(t *testing.T) *approvalHITLHarness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "write",
		ToolCalls: []llm.MockToolCall{{
			ID: "call_write", Name: "command", Args: map[string]any{"command": "printf x > a.txt"},
		}},
		FollowUpText: "done",
	}}})
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
	// Tool authorization is independent of workflow content review.
	manifest, err := h.Workflows.Manager.Resolver.Overlay.Get("implement", "1.0.0")
	testutil.FailErr(t, "load approval fixture workflow", err)
	manifest.Controls.ContentReview = nil
	for i := range manifest.PhaseDefs {
		manifest.PhaseDefs[i].ContentReview = nil
	}
	h.RegisterManifest(manifest)
	ctx := t.Context()
	projectDir := t.TempDir()
	forceWriteAsk(t, projectDir)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create session in store", err)
	if err := h.Sessions.Manager.Chats.SetAgentType(ctx, sess.ID, "implementer"); err != nil {
		testutil.FailErr(t, "h.Sessions.Manager.Chats.SetAgentType failed", err)
	}
	sess.AgentType = "implementer"
	// Progress lets write reach the approval gate.
	h.SeedProgress(t, ctx, sess.ID)
	return &approvalHITLHarness{
		ctx:           ctx,
		ownerCtx:      h.OwnerCtx(t, ctx),
		store:         h.Store,
		projectDir:    projectDir,
		mgr:           h.Sessions.Manager,
		checkpointMgr: h.Sessions.Checkpoints,
		hub:           h.MemoryHub(),
		srv:           h.Server,
		sess:          sess,
	}
}

// deniedCopy returns the bundled approval denial.
func deniedCopy(t *testing.T) string {
	t.Helper()
	cfg, err := approvaloutcome.Load()
	testutil.FailErr(t, "load approval-outcome catalog", err)
	return approvaloutcome.NewCatalog(cfg).Message(approvaloutcome.CodeApprovalDenied, nil)
}

func (h *approvalHITLHarness) waitPending(t *testing.T, done <-chan error) string {
	t.Helper()
	var checkpointID string
	testutil.WaitFor(t, "the approval is pending", func() bool {
		select {
		case err := <-done:
			t.Fatalf("prompt completed before approval: %v", err)
		default:
		}
		kind := wire.CheckpointKindToolApproval
		pending, err := h.checkpointMgr.ListPending(h.ctx, h.sess.ID, &kind)
		if err == nil && len(pending) == 1 {
			checkpointID = pending[0].ID
			return true
		}
		return false
	})
	return checkpointID
}

// approveOnceBody approves the pending card with its own one-shot option,
// granting any path it names at that exact path.
func (h *approvalHITLHarness) approveOnceBody(t *testing.T, checkpointID string) string {
	t.Helper()
	kind := wire.CheckpointKindToolApproval
	pending, err := h.checkpointMgr.ListPending(h.ctx, h.sess.ID, &kind)
	testutil.FailErr(t, "list pending approvals", err)
	for _, checkpoint := range pending {
		if checkpoint.ID != checkpointID || checkpoint.ToolApproval == nil {
			continue
		}
		plan := checkpoint.ToolApproval.Plan
		for _, option := range plan.Options {
			if option.Rung != wire.ApprovalOptionRungOnce || option.Disabled {
				continue
			}
			body, err := json.Marshal(wire.ResolveCheckpointRequest{
				Kind: wire.CheckpointKindToolApproval, Action: wire.ApprovalActionApprove,
				OptionID: option.ID, PathRungs: make([]int, len(plan.PathSubjects)),
			})
			testutil.FailErr(t, "encode approval", err)
			return string(body)
		}
	}
	t.Fatalf("approval %s offers no one-shot option", checkpointID)
	return ""
}

func (h *approvalHITLHarness) runPrompt(t *testing.T) chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := h.mgr.Submissions.Prompt(h.ctx, h.sess.ID, "please write file")
		done <- err
	}()
	return done
}

func TestApprovalHITLApproveCompletesTool(t *testing.T) {
	h := newApprovalHITLHarness(t)

	done := h.runPrompt(t)
	decisionID := h.waitPending(t, done)

	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+h.sess.ID+"/checkpoints/"+decisionID, strings.NewReader(h.approveOnceBody(t, decisionID)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("approve status = %d body = %s", w.Code, w.Body.String())
	}

	if err := <-done; err != nil {
		testutil.FailErr(t, "operation failed", err)
	}

	if _, err := os.Stat(filepath.Join(h.projectDir, "a.txt")); err != nil {
		t.Fatalf("expected written file: %v", err)
	}
}

func TestApprovalHITLRejectBlocksTool(t *testing.T) {
	h := newApprovalHITLHarness(t)

	done := h.runPrompt(t)
	decisionID := h.waitPending(t, done)
	if _, err := h.checkpointMgr.ResolveCheckpoint(h.ownerCtx, h.sess.ID, decisionID, wire.CheckpointKindToolApproval, &hitl.DecisionResult{Approved: false}, nil); err != nil {
		testutil.FailErr(t, "h.checkpointMgr.ResolveCheckpoint failed", err)
	}
	if err := <-done; err != nil {
		testutil.FailErr(t, "operation failed", err)
	}

	ok, err := h.checkpointMgr.SessionApprovalDenied(h.ctx, h.sess.ID)
	if err != nil || !ok {
		t.Fatalf("SessionApprovalDenied = %v err=%v", ok, err)
	}

	msgs, err := h.store.Transcript.GetMessages(h.ctx, h.sess.ID)
	testutil.FailErr(t, "h.store.GetMessages failed", err)
	h.assertDeniedCommand(t, msgs)
}

func TestApprovalHITLRejectViaHTTP(t *testing.T) {
	h := newApprovalHITLHarness(t)

	done := h.runPrompt(t)
	decisionID := h.waitPending(t, done)

	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+h.sess.ID+"/checkpoints/"+decisionID, strings.NewReader(`{"kind":"tool_approval","action":"reject"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("reject status = %d body = %s", w.Code, w.Body.String())
	}

	if err := <-done; err != nil {
		testutil.FailErr(t, "operation failed", err)
	}

	ok, err := h.checkpointMgr.SessionApprovalDenied(h.ctx, h.sess.ID)
	if err != nil || !ok {
		t.Fatalf("SessionApprovalDenied = %v err=%v", ok, err)
	}

	msgs, err := h.store.Transcript.GetMessages(h.ctx, h.sess.ID)
	testutil.FailErr(t, "h.store.GetMessages failed", err)
	h.assertDeniedCommand(t, msgs)
}

func TestApprovalHITLRejectsClientAuthoredEdit(t *testing.T) {
	h := newApprovalHITLHarness(t)

	done := h.runPrompt(t)
	decisionID := h.waitPending(t, done)

	body := `{"kind":"tool_approval","action":"edit","edited_args":{"path":"via-http.txt","content":"z"}}`
	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+h.sess.ID+"/checkpoints/"+decisionID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("edit status = %d body = %s, want 400", w.Code, w.Body.String())
	}

	approve := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+h.sess.ID+"/checkpoints/"+decisionID, strings.NewReader(h.approveOnceBody(t, decisionID)))
	approve.Header.Set("Content-Type", "application/json")
	approved := httptest.NewRecorder()
	h.srv.ServeHTTP(approved, approve)
	if approved.Code != http.StatusOK {
		t.Fatalf("approve status = %d body = %s", approved.Code, approved.Body.String())
	}
	if err := <-done; err != nil {
		testutil.FailErr(t, "operation failed", err)
	}
	if _, err := os.Stat(filepath.Join(h.projectDir, "a.txt")); err != nil {
		t.Fatalf("expected original approved file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.projectDir, "via-http.txt")); !os.IsNotExist(err) {
		t.Fatalf("client-authored replacement must not exist: %v", err)
	}
}

func (h *approvalHITLHarness) assertDeniedCommand(t *testing.T, messages []wire.Message) {
	t.Helper()
	for _, message := range messages {
		if message.ToolResult == nil || message.ToolResult.ToolCallID != "call_write" {
			continue
		}
		_, body, _, ok := hostmarker.SplitToolJSONBody(message.Content)
		if !ok {
			t.Fatalf("command denial has no outcome: %q", message.Content)
		}
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode denied command", json.Unmarshal([]byte(body), &outcome))
		if outcome.Refusal == nil || outcome.Refusal.Code != approvaloutcome.CodeApprovalDenied || outcome.CompletedEffects != 0 || outcome.Status == 0 {
			t.Fatalf("denied command outcome = %+v", outcome)
		}
		if _, err := os.Stat(filepath.Join(h.projectDir, "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("denied command changed file: %v", err)
		}
		return
	}
	t.Fatal("denied command has no tool result")
}
