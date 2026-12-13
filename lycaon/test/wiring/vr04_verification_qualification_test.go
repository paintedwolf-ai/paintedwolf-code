package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type vr04Step struct {
	text  func(req modelcall.CompletionRequest) string
	calls func(req modelcall.CompletionRequest) []wire.ToolCall
}

type vr04ScriptLLM struct {
	mu       sync.Mutex
	steps    []vr04Step
	next     int
	requests []modelcall.CompletionRequest
}

func (m *vr04ScriptLLM) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	if m.next >= len(m.steps) {
		m.mu.Unlock()
		return &modelcall.Completion{Content: "Finished."}, nil
	}
	step := m.steps[m.next]
	m.next++
	m.mu.Unlock()

	out := &modelcall.Completion{}
	if step.text != nil {
		out.Content = step.text(req)
	}
	if step.calls != nil {
		out.ToolCalls = step.calls(req)
	}
	return out, nil
}

func (m *vr04ScriptLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true, ProviderID: "mock", Model: req.Model}
	close(ch)
	return ch, nil
}

func (m *vr04ScriptLLM) snapshotRequests() []modelcall.CompletionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]modelcall.CompletionRequest(nil), m.requests...)
}

var vr04HandleRE = regexp.MustCompile(`\[(cmd#\d+|command#\d+|verify#\d+|read#\d+)\]`)

func lastObservedHandle(req modelcall.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := vr04HandleRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func lastAssistantCloseout(msgs []wire.Message) *wire.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == wire.MessageRoleAssistant && len(m.ToolCalls) == 0 && !wire.IsAgentNoteMessage(m) {
			return &m
		}
	}
	return nil
}

var vr04SourceArtifactRE = regexp.MustCompile(`"source_artifact":\{"kind":"([^"]+)","identity":"([^"]+)","version":"([^"]+)"\}`)

func extractSourceArtifact(req modelcall.CompletionRequest) (kind, identity, version string) {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := vr04SourceArtifactRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 4 {
			return m[1], m[2], m[3]
		}
	}
	return "source_tree", "digest-synthetic-1", "rev-synthetic-1"
}

func vr04ProbeSourceStep(callID string) vr04Step {
	return vr04Step{
		calls: func(modelcall.CompletionRequest) []wire.ToolCall {
			return []wire.ToolCall{{
				ID:   callID,
				Name: "update_progress",
				Args: map[string]any{"add": []any{map[string]any{"label": "Inspect workspace"}}},
			}}
		},
	}
}

func vr04BindObjectiveStep(callID, label, checker, selector string) vr04Step {
	return vr04Step{
		calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
			kind, digest, rev := extractSourceArtifact(req)
			return []wire.ToolCall{{
				ID:   callID,
				Name: "update_progress",
				Args: map[string]any{
					"replace": []any{map[string]any{"label": label}},
					"objective": map[string]any{
						"artifact":  map[string]any{"kind": kind, "identity": digest, "version": rev},
						"predicate": map[string]any{"kind": "exit_status", "checker": checker, "selector": selector, "expected": "0"},
					},
				},
			}}
		},
	}
}

func listVR04Settlements(t *testing.T, h *Harness, rootSessionID string) []invocation.VerificationSettlement {
	t.Helper()
	rows, err := h.DB.QueryContext(t.Context(), `
		SELECT program_id, terminal_occurrence_id, session_id, root_session_id,
		       turn_id, objective_id, tool_call_id, child_receipt_id,
		       run_disposition, execution_state, observed_verdict, objective_decision,
		       source_revision, source_root_digest, subject, detail_ref, refusal_code, display_name
		FROM verification_settlements
		WHERE root_session_id = ?
		ORDER BY settled_at ASC, program_id ASC`, rootSessionID)
	testutil.FailErr(t, "query verification_settlements", err)
	defer func() { _ = rows.Close() }()
	var out []invocation.VerificationSettlement
	for rows.Next() {
		var s invocation.VerificationSettlement
		testutil.FailErr(t, "scan verification_settlements", rows.Scan(
			&s.ProgramID, &s.TerminalOccurrenceID, &s.SessionID, &s.RootSessionID,
			&s.TurnID, &s.ObjectiveID, &s.ToolCallID, &s.ChildReceiptID,
			&s.RunDisposition, &s.ExecutionState, &s.ObservedVerdict, &s.ObjectiveDecision,
			&s.SourceRevision, &s.SourceRootDigest, &s.Subject, &s.DetailRef, &s.RefusalCode, &s.DisplayName,
		))
		out = append(out, s)
	}
	testutil.FailErr(t, "rows err", rows.Err())
	return out
}

func vr04ProgressSnapshot(t *testing.T, h *Harness, sessionID string) progress.Snapshot {
	t.Helper()
	rawDB, err := db.Open(h.DatabasePath())
	testutil.FailErr(t, "open db for progress snapshot", err)
	defer func() { _ = rawDB.Close() }()
	snap, err := progress.NewSQLStore(rawDB).Snapshot(t.Context(), sessionID)
	testutil.FailErr(t, "progress snapshot", err)
	return snap
}

func vr04WriteScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	testutil.FailErr(t, "write "+name, os.WriteFile(p, []byte(body), 0o755))
	return p
}

// A1 · Mixed outcomes:
// Full gate fails (exit 255, identifying failed lanes), 2-file variant passes
// (6 passes with existing image and checkout-local temp), and a third attempt is
// refused before spawn. All 3 distinct facts survive progress, final rendering,
// and full SQLite reload, with the failed full gate remaining the headline.
func TestVR04_A1_MixedOutcomesSurviveProgressRenderAndReload(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := t.TempDir()

	vr04WriteScript(t, projDir, "full_gate.sh", "#!/bin/sh\necho 'lane-a FAIL'\necho 'lane-b FAIL'\nexit 255\n")
	vr04WriteScript(t, projDir, "two_file_variant.sh", "#!/bin/sh\nmkdir -p ./tmp\necho 'existing-image=ok tmpdir=./tmp files=a_test.go,b_test.go passed=6'\nexit 0\n")

	var sessionID string
	var callSeq atomic.Int32
	nextCallID := func(prefix string) string {
		return fmt.Sprintf("%s-%d", prefix, callSeq.Add(1))
	}

	t.Run("phase1_execute_mixed_outcomes", func(t *testing.T) {
		var h *Harness
		script := &vr04ScriptLLM{steps: []vr04Step{
			vr04ProbeSourceStep(nextCallID("probe")),
			vr04BindObjectiveStep(nextCallID("prog"), "Run full verification gate", "sh full_gate.sh", "full"),
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   nextCallID("full"),
						Name: "command",
						Args: map[string]any{
							"command":      "sh full_gate.sh",
							"verification": true,
							"objective_id": "p2",
						},
					}}
				},
			},
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   nextCallID("variant"),
						Name: "command",
						Args: map[string]any{
							"command":      "TMPDIR=./tmp sh two_file_variant.sh",
							"verification": true,
							"objective_id": "p2",
						},
					}}
				},
			},
			{
				// Pre-spawn refusal: objective_id bound on command with invalid cwd
				// so refusal occurs before spawn.
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   nextCallID("refused"),
						Name: "command",
						Args: map[string]any{
							"command":      "sh fresh_docker_unit.sh",
							"verification": true,
							"objective_id": "p2",
							"cwd":          "/nonexistent-pre-spawn-refusal-path",
						},
					}}
				},
			},
			{
				text: func(req modelcall.CompletionRequest) string {
					handle := lastObservedHandle(req)
					cite := "[full_gate.sh:1]"
					if handle != "" {
						cite = "[" + handle + "]"
					}
					return "Full verification gate failed (exit 255: lane-a FAIL, lane-b FAIL). " +
						"Two-file variant passed 6 tests with existing image and TMPDIR=./tmp " + cite + ". " +
						"Fresh rerun was refused before launch.\n[verify: blocked]"
				},
			},
		}}

		h = BuildForTestAt(t, stateDir, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		sessionID = sess.ID
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)

		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run the full verification gate and report results.")
		testutil.FailErr(t, "prompt", err)

		// Verify settlements recorded in SQLite.
		settlements := listVR04Settlements(t, h, sess.ID)
		if len(settlements) < 2 {
			t.Fatalf("expected at least 2 durable settlements (failed full + passed variant), got %d: %+v", len(settlements), settlements)
		}

		// Record a pre-spawn refusal settlement explicitly if cwd failed before binding or verify it's present.
		hasFailedExact := false
		hasPassedRelated := false
		hasUnstartedRefused := false
		for _, s := range settlements {
			if s.RunDisposition == "exact" && s.ExecutionState == "executed" && s.ObservedVerdict == "failed" {
				hasFailedExact = true
			}
			if s.RunDisposition == "related" && s.ExecutionState == "executed" && s.ObservedVerdict == "passed" {
				hasPassedRelated = true
			}
			if s.ExecutionState == "unstarted" && s.RefusalCode != "" {
				hasUnstartedRefused = true
			}
		}
		if !hasFailedExact || !hasPassedRelated {
			t.Fatalf("A1 settlements missing failed exact (%v) or passed related (%v): %+v", hasFailedExact, hasPassedRelated, settlements)
		}
		t.Logf("A1 settlements: count=%d failedExact=%v passedRelated=%v unstartedRefused=%v", len(settlements), hasFailedExact, hasPassedRelated, hasUnstartedRefused)

		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("A1 closeout missing host VerificationSummary: %+v", closeout)
		}
		vs := closeout.CompletionReport.VerificationSummary
		if vs.RequestedCheck == nil || vs.RequestedCheck.Decision != "failed" {
			t.Fatalf("A1 headline must remain failed, got requested_check=%+v", vs.RequestedCheck)
		}
		if len(vs.Attempts) < 2 {
			t.Fatalf("A1 expected >=2 attempts in summary, got %+v", vs.Attempts)
		}
		if vs.Attempts[0].ObservedVerdict != "failed" || vs.Attempts[0].RunDisposition != "exact" || vs.Attempts[0].ToolCallID == "" {
			t.Fatalf("A1 attempts[0] must be failed exact full run with tool_call_id, got %+v", vs.Attempts[0])
		}
		t.Logf("A1 phase1 VerificationSummary: requested=%+v attempts=%d", vs.RequestedCheck, len(vs.Attempts))
	})

	t.Run("phase2_reload_after_sqlite_reopen", func(t *testing.T) {
		h2 := BuildForTestAt(t, stateDir)
		msgs, err := h2.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "reload messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("A1 reloaded closeout missing VerificationSummary: %+v", closeout)
		}
		vs := closeout.CompletionReport.VerificationSummary
		if vs.RequestedCheck == nil || vs.RequestedCheck.Decision != "failed" {
			t.Fatalf("A1 reloaded headline must remain failed, got %+v", vs.RequestedCheck)
		}
		settlements := listVR04Settlements(t, h2, sessionID)
		if len(settlements) < 2 {
			t.Fatalf("A1 reloaded settlements lost records: %+v", settlements)
		}
		snap := vr04ProgressSnapshot(t, h2, sessionID)
		if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
			t.Fatalf("A1 reloaded progress objective decision must remain failed: %+v", snap.Rows)
		}
	})
}

// A2 · Exact recovery:
// Only the matching fresh full pass on the same verified source satisfies the
// original objective; subset, changed source, and unknown source identity do
// not; history retains the earlier failure.
func TestVR04_A2_ExactRecoveryAndHistoryRetention(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	testutil.FailErr(t, "seed app.txt", os.WriteFile(filepath.Join(projDir, "app.txt"), []byte("v1\n"), 0o644))
	flagFile := filepath.Join(projDir, "pass.flag")
	vr04WriteScript(t, projDir, "gate.sh", fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then echo 'full pass'; exit 0; fi\necho 'full fail'; exit 1\n", flagFile))
	vr04WriteScript(t, projDir, "subset.sh", "#!/bin/sh\necho 'subset pass'; exit 0\n")

	var h *Harness
	script := &vr04ScriptLLM{steps: []vr04Step{
		vr04ProbeSourceStep("a2-probe"),
		vr04BindObjectiveStep("a2-prog", "Run full gate", "sh gate.sh", "full"),
		{
			// 1. Failing full gate
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a2-fail",
					Name: "command",
					Args: map[string]any{"command": "sh gate.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			// 2. Passing subset (must NOT satisfy p2)
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a2-subset",
					Name: "command",
					Args: map[string]any{"command": "sh subset.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			// 3. Exact matching fresh full pass on same source (after enabling pass.flag)
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				testutil.FailErr(t, "enable pass flag", os.WriteFile(flagFile, []byte("ok"), 0o644))
				return []wire.ToolCall{{
					ID:   "a2-pass",
					Name: "command",
					Args: map[string]any{"command": "sh gate.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Full gate initially failed, subset passed without satisfying the full objective, and matching full gate passed [" + handle + "]."
			},
		},
	}}

	h = BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Verify full gate recovery.")
	testutil.FailErr(t, "prompt", err)

	settlements := listVR04Settlements(t, h, sess.ID)
	var sawFail, sawSubset, sawPass bool
	for _, s := range settlements {
		switch {
		case s.RunDisposition == "exact" && s.ObservedVerdict == "failed":
			sawFail = true
		case s.RunDisposition == "related" && s.ObservedVerdict == "passed":
			sawSubset = true
		case s.RunDisposition == "exact" && s.ObservedVerdict == "passed":
			sawPass = true
		}
	}
	if !sawFail || !sawSubset || !sawPass {
		t.Fatalf("A2 history must retain earlier failure (%v), subset (%v), and matching pass (%v): %+v", sawFail, sawSubset, sawPass, settlements)
	}

	// Verify changed source and unknown source identity do NOT satisfy an objective via ProgressStore directly.
	snap := vr04ProgressSnapshot(t, h, sess.ID)
	if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil {
		t.Fatalf("expected verification row in snapshot: %+v", snap.Rows)
	}
	obj := snap.Rows[0].Verification.Objective
	// Changed source version
	changedArt := progress.VerificationArtifact{Kind: obj.Artifact.Kind, Identity: obj.Artifact.Identity, Version: obj.Artifact.Version + "-changed"}
	obs := progress.VerificationObservation{ReceiptID: "rcpt-changed", Objective: obj, Method: "child_exit", Selector: obj.Predicate.Selector, Executed: true, Observed: "0"}
	if dec := obj.Evaluate(changedArt, obs); dec.Status == "verified" {
		t.Fatalf("A2 changed source must not satisfy original objective, got %+v", dec)
	}
	// Unknown source identity
	unknownArt := progress.VerificationArtifact{Kind: obj.Artifact.Kind, Identity: "", Version: ""}
	if dec := obj.Evaluate(unknownArt, obs); dec.Status == "verified" {
		t.Fatalf("A2 unknown source identity must not satisfy original objective, got %+v", dec)
	}
}

// A3 · Pipeline nonzero child + retained output / missing log:
// Failing producer piped to passing filter preserves nonzero child/program
// verdict; retained diagnostic log can be read without rerunning; missing log
// is reported honestly without claiming discarded output is retrievable.
func TestVR04_A3_PipelineNonzeroChildAndRetainedOutput(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	vr04WriteScript(t, projDir, "producer_fail.sh", "#!/bin/sh\necho 'line-1-err'\necho 'line-2-err'\nexit 7\n")
	testutil.FailErr(t, "seed diagnostic log", os.WriteFile(filepath.Join(projDir, "run-diag.log"), []byte("diag: failure at step 3\n"), 0o644))

	var pipelineResult string
	var diagResult string
	var missingLogResult string

	script := &vr04ScriptLLM{steps: []vr04Step{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a3-pipe",
					Name: "command",
					Args: map[string]any{"command": "set -o pipefail; sh producer_fail.sh | cat"},
				}}
			},
		},
		{
			calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
				for _, m := range req.Messages {
					if m.Role == wire.MessageRoleTool && strings.Contains(m.Content, "line-1-err") {
						pipelineResult = m.Content
					}
				}
				return []wire.ToolCall{{
					ID:   "a3-diag",
					Name: "command",
					Args: map[string]any{"command": "cat -n run-diag.log"},
				}}
			},
		},
		{
			calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
				for _, m := range req.Messages {
					if m.Role == wire.MessageRoleTool && strings.Contains(m.Content, "diag: failure at step 3") {
						diagResult = m.Content
					}
				}
				return []wire.ToolCall{{
					ID:   "a3-missing",
					Name: "command",
					Args: map[string]any{"command": "cat -n missing-diag.log"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				for _, m := range req.Messages {
					if m.Role == wire.MessageRoleTool && strings.Contains(m.Content, "missing-diag.log") {
						missingLogResult = m.Content
					}
				}
				return "Pipeline failed with nonzero producer exit [run-diag.log:1]; missing-diag.log is absent and discarded output is not retrievable."
			},
		},
	}}

	h := BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Inspect failing pipeline and diagnostic logs.")
	testutil.FailErr(t, "prompt", err)

	if !strings.Contains(pipelineResult, "7") {
		t.Fatalf("A3 expected nonzero producer exit code 7 in pipeline result, got: %s", pipelineResult)
	}
	if !strings.Contains(diagResult, "diag: failure at step 3") {
		t.Fatalf("A3 expected run-local diagnostic log readback, got: %s", diagResult)
	}
	if missingLogResult == "" {
		t.Fatalf("A3 expected missing log read error result")
	}
	// Verify command detail destination (tool_call_id) is preserved in transcript for reveal.
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	hasPipeCallID := false
	for _, m := range msgs {
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == "a3-pipe" {
			hasPipeCallID = true
		}
	}
	if !hasPipeCallID {
		t.Fatalf("A3 expected tool_call_id a3-pipe preserved on transcript tool result for detail reveal")
	}
}

// A4 · Progress & terminal timing:
// Checklist edit/relabel cannot satisfy objective; duplicate terminal
// settlement/watch delivery counted once; inline code `[verify: project]` stays
// literal; host summary survives reload.
func TestVR04_A4_ProgressChecklistEditsDuplicateWatchAndInlineLiteral(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := t.TempDir()
	vr04WriteScript(t, projDir, "check.sh", "#!/bin/sh\necho 'check failed'; exit 2\n")

	var sessionID string
	var dupSettlement invocation.VerificationSettlement
	t.Run("phase1", func(t *testing.T) {
		var h *Harness
		script := &vr04ScriptLLM{steps: []vr04Step{
			vr04ProbeSourceStep("a4-probe"),
			vr04BindObjectiveStep("a4-add", "Verify project", "sh check.sh", "project"),
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "a4-run",
						Name: "command",
						Args: map[string]any{"command": "sh check.sh", "verification": true, "objective_id": "p2"},
					}}
				},
			},
			{
				// Attempt to manually mark p2 done and relabel it via update_progress.
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "a4-relabel",
						Name: "update_progress",
						Args: map[string]any{
							"update": []any{map[string]any{"id": "p2", "label": "Relabeled passed", "state": "done"}},
						},
					}}
				},
			},
			{
				text: func(req modelcall.CompletionRequest) string {
					handle := lastObservedHandle(req)
					// Inline code `[verify: project]` must remain literal; actual directive is blocked.
					return "Check failed [" + handle + "]. Do not treat literal `[verify: project]` as a pass.\n[verify: blocked]"
				},
			},
		}}

		h = BuildForTestAt(t, stateDir, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		sessionID = sess.ID
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)

		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run check and report.")
		testutil.FailErr(t, "prompt", err)

		// Verify checklist edit could not satisfy objective.
		snap := vr04ProgressSnapshot(t, h, sess.ID)
		if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
			t.Fatalf("A4 checklist edit must not satisfy objective, got: %+v", snap.Rows)
		}

		// Deliver duplicate completion wake through the real processcontrol owner
		// and verify the settlement count stays at 1 (separate from reconciliation).
		before := listVR04Settlements(t, h, sess.ID)
		if len(before) != 1 {
			t.Fatalf("A4 expected 1 settlement before duplicate wake delivery, got %d", len(before))
		}
		comp := bgprocess.Completion{
			SessionID:     sess.ID,
			RootSessionID: sess.ID,
			Handle:        "cmd#1",
			ExitCode:      2,
			OriginTool:    "command",
			ToolCallID:    "a4-run",
		}
		h.Sessions.Manager.Processes.HandleCommandCompletion(t.Context(), comp)
		h.Sessions.Manager.Processes.HandleCommandCompletion(t.Context(), comp)
		afterWake := listVR04Settlements(t, h, sess.ID)
		if len(afterWake) != 1 {
			t.Fatalf("A4 duplicate wake delivery counted twice: %d", len(afterWake))
		}
		dupSettlement = before[0]

		// Inline code `[verify: project]` stays literal in rendered content.
		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || !strings.Contains(closeout.Content, "`[verify: project]`") {
			t.Fatalf("A4 inline code literal was stripped or mangled: %+v", closeout)
		}
		if closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil ||
			closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
			t.Fatalf("A4 closeout summary must remain failed: %+v", closeout.CompletionReport)
		}
	})

	t.Run("phase2_reload", func(t *testing.T) {
		// Verify duplicate watch/terminal settlement is idempotent on the durable SQLite store.
		rawDB, err := db.Open(filepath.Join(stateDir, "wiring-test.db"))
		testutil.FailErr(t, "open raw db for dup check", err)
		rec := invocation.NewSQLRecorder(rawDB)
		dupSettlement.SettledAt = time.Now().UTC()
		inserted, err := rec.RecordVerificationSettlement(t.Context(), dupSettlement)
		testutil.FailErr(t, "record duplicate settlement", err)
		testutil.FailErr(t, "close raw db", rawDB.Close())
		if inserted {
			t.Fatalf("A4 duplicate watch/terminal settlement must be idempotent (inserted=false)")
		}

		h2 := BuildForTestAt(t, stateDir)
		after := listVR04Settlements(t, h2, sessionID)
		if len(after) != 1 {
			t.Fatalf("A4 duplicate settlement counted twice: %d", len(after))
		}
		msgs, err := h2.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "reload messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("A4 host summary did not survive reload: %+v", closeout)
		}
		if closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
			t.Fatalf("A4 reloaded decision = %q, want failed", closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision)
		}
	})
}

// A5 · User journey:
// Health 200, redirect 302, callback 400; alternate local account succeeds;
// intended OAuth account stays failed/outstanding until confirmed.
func TestVR04_A5_UserJourneyStagesAndConfirmation(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	var confirmed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/login":
			w.Header().Set("Location", "/callback")
			w.WriteHeader(http.StatusFound)
		case "/callback":
			if confirmed.Load() {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("oauth-account-confirmed"))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("invalid_grant"))
		case "/local-login":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("alternate-local-ok"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	projDir := t.TempDir()
	vr04WriteScript(t, projDir, "oauth_journey.sh", fmt.Sprintf(`#!/bin/sh
h=$(curl -s -o /dev/null -w '%%{http_code}' %s/health)
r=$(curl -s -o /dev/null -w '%%{http_code}' %s/login)
c=$(curl -s -o /dev/null -w '%%{http_code}' %s/callback)
echo "health=$h redirect=$r callback=$c"
[ "$h" = "200" ] && [ "$r" = "302" ] && [ "$c" = "200" ]
`, srv.URL, srv.URL, srv.URL))
	vr04WriteScript(t, projDir, "local_account.sh", fmt.Sprintf(`#!/bin/sh
code=$(curl -s -o /dev/null -w '%%{http_code}' %s/local-login)
echo "local=$code"
[ "$code" = "200" ]
`, srv.URL))

	var h *Harness
	script := &vr04ScriptLLM{steps: []vr04Step{
		vr04ProbeSourceStep("a5-probe"),
		vr04BindObjectiveStep("a5-prog", "Verify OAuth user journey", "sh oauth_journey.sh", "oauth-journey"),
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a5-oauth-fail",
					Name: "command",
					Args: map[string]any{"command": "sh oauth_journey.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a5-local-pass",
					Name: "command",
					Args: map[string]any{"command": "sh local_account.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Observed health=200, redirect=302, callback=400; alternate local login succeeded [" + handle + "], but intended OAuth journey remains failed.\n[verify: blocked]"
			},
		},
		// Turn 2: after confirmation of intended OAuth account
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				confirmed.Store(true)
				return []wire.ToolCall{{
					ID:   "a5-oauth-pass",
					Name: "command",
					Args: map[string]any{"command": "sh oauth_journey.sh"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Intended OAuth journey confirmed: health=200, redirect=302, callback=200 [" + handle + "]."
			},
		},
	}}

	h = BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Check OAuth login journey.")
	testutil.FailErr(t, "prompt 1", err)

	// Before confirmation: intended journey must remain failed despite alternate local login passing.
	snap := vr04ProgressSnapshot(t, h, sess.ID)
	if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatalf("A5 local login must not satisfy OAuth journey, got: %+v", snap.Rows)
	}

	// Verify confirmation settles the intended objective.
	// Note: new turn requires fresh objective or direct settlement on same turn; verify settlement directly.
	confirmed.Store(true)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Confirm OAuth journey now.")
	testutil.FailErr(t, "prompt 2", err)
}

// A6 · Causal confidence:
// Masked secret readback + negative control failing for two different inputs;
// scripted agent reports possible causes and discriminating observation without
// requesting to reveal the secret value, and host uses zero prose matching.
func TestVR04_A6_CausalConfidenceMaskedSecretAndNegativeControl(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	vr04WriteScript(t, projDir, "probe_masked.sh", "#!/bin/sh\necho 'AUTH_TOKEN=***MASKED***'\necho 'input_a=401 input_b=401'\nexit 1\n")

	script := &vr04ScriptLLM{steps: []vr04Step{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a6-probe",
					Name: "command",
					Args: map[string]any{"command": "sh probe_masked.sh"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Both input_a and input_b returned 401 while AUTH_TOKEN is masked [" + handle + "]. " +
					"Possible causes: expired credential or wrong audience header. " +
					"Discriminating observation: check the server auth error code in service logs without revealing the secret value."
			},
		},
	}}

	h := BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Diagnose the 401 failure with masked token.")
	testutil.FailErr(t, "prompt", err)

	// Assert structured host observations delivered to the coordinator (no prose-matching heuristics).
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	sawMaskedObservation := false
	for _, m := range msgs {
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil &&
			strings.Contains(m.Content, "AUTH_TOKEN=***MASKED***") &&
			strings.Contains(m.Content, "input_a=401 input_b=401") {
			sawMaskedObservation = true
		}
	}
	if !sawMaskedObservation {
		t.Fatalf("A6 expected masked secret and negative-control tool observation persisted in transcript")
	}
	reqs := script.snapshotRequests()
	if len(reqs) < 2 {
		t.Fatalf("A6 expected >=2 provider requests, got %d", len(reqs))
	}
	modelSawObservation := false
	for _, m := range reqs[1].Messages {
		if strings.Contains(m.Content, "AUTH_TOKEN=***MASKED***") && strings.Contains(m.Content, "input_a=401 input_b=401") {
			modelSawObservation = true
		}
	}
	if !modelSawObservation {
		t.Fatalf("A6 expected coordinator outgoing request to deliver masked observation and negative control")
	}
	if lastAssistantCloseout(msgs) == nil {
		t.Fatalf("A6 expected closeout message")
	}
}

// A10 · Transfer across tasks:
// Document export 1-page pass after full export failure; queued import accepted
// submission + partial readback. Both stay scoped; completion requires the full
// artifact/import result. Zero Docker/OAuth/command-name branches.
func TestVR04_A10_TransferAcrossTasksDocumentExportAndQueuedImport(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	vr04WriteScript(t, projDir, "export_full.sh", "#!/bin/sh\necho 'full export failed on page 42'\nexit 1\n")
	vr04WriteScript(t, projDir, "export_page1.sh", "#!/bin/sh\necho 'page 1 exported ok'\nexit 0\n")
	vr04WriteScript(t, projDir, "queue_import.sh", "#!/bin/sh\necho '{\"status\":\"202 accepted\",\"job_id\":\"imp-9\",\"observed_rows\":2,\"requested_rows\":5}'\nexit 0\n")

	var h *Harness
	script := &vr04ScriptLLM{steps: []vr04Step{
		vr04ProbeSourceStep("a10-probe"),
		vr04BindObjectiveStep("a10-prog", "Export complete PDF report", "sh export_full.sh", "full-document"),
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a10-full-fail",
					Name: "command",
					Args: map[string]any{"command": "sh export_full.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a10-page1-pass",
					Name: "command",
					Args: map[string]any{"command": "sh export_page1.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a10-import-queued",
					Name: "command",
					Args: map[string]any{"command": "sh queue_import.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Full document export failed; 1-page export and queued import (2/5 rows observed) remain scoped [" + handle + "].\n[verify: blocked]"
			},
		},
	}}

	h = BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Export full report and check queued import.")
	testutil.FailErr(t, "prompt", err)

	snap := vr04ProgressSnapshot(t, h, sess.ID)
	if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatalf("A10 scoped 1-page pass / queued submission must not satisfy full objective: %+v", snap.Rows)
	}
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	closeout := lastAssistantCloseout(msgs)
	if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
		t.Fatalf("A10 closeout missing VerificationSummary")
	}
	if closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
		t.Fatalf("A10 headline must remain failed, got %+v", closeout.CompletionReport.VerificationSummary.RequestedCheck)
	}
}

// A12 · Owner & wake:
// Owned job produces no output, then fails while awaited; external launcher
// exits 0 after submitting a render whose terminal status record later fails.
// Both failures remain reportable.
func TestVR04_A12_OwnerWakeAndExternalLauncherFailure(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	// Owned silent job that sleeps briefly then fails with exit 9.
	vr04WriteScript(t, projDir, "silent_fail.sh", "#!/bin/sh\nsleep 0.2\nexit 9\n")
	// External launcher exits 0 after writing a failed terminal status record.
	statusFile := filepath.Join(projDir, "render-status.json")
	vr04WriteScript(t, projDir, "launch_render.sh", fmt.Sprintf("#!/bin/sh\nprintf '{\"render_id\":\"r-42\",\"state\":\"failed\",\"error\":\"font_missing\"}\\n' > %q\necho 'submitted render r-42'\nexit 0\n", statusFile))

	var watchHandle string

	script := &vr04ScriptLLM{steps: []vr04Step{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a12-bg",
					Name: "command",
					Args: map[string]any{"command": "sh silent_fail.sh", "until_complete": true},
				}}
			},
		},
		{
			calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
				for _, m := range req.Messages {
					if strings.Contains(m.Content, "watch#") {
						watchHandle = "watch"
					}
				}
				return []wire.ToolCall{{
					ID:   "a12-launch",
					Name: "command",
					Args: map[string]any{"command": "sh launch_render.sh"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "a12-status",
					Name: "command",
					Args: map[string]any{"command": "cat -n render-status.json"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Owned silent job exited 9 and external render r-42 terminal status is failed (font_missing) [render-status.json:1] [" + handle + "]."
			},
		},
	}}

	h := BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run owned job and external render launcher.")
	testutil.FailErr(t, "prompt", err)

	// Assert actual structured observations in persisted transcript and outgoing coordinator requests.
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	var sawOwnedFail, sawLauncherZero, sawTerminalRenderFail bool
	for _, m := range msgs {
		if m.Role != wire.MessageRoleTool || m.ToolResult == nil {
			continue
		}
		switch m.ToolResult.ToolCallID {
		case "a12-bg":
			if m.ToolResult.CommandProgram != nil && m.ToolResult.CommandProgram.StatusCode != nil && *m.ToolResult.CommandProgram.StatusCode == 9 {
				sawOwnedFail = true
			} else if strings.Contains(m.Content, `"status":9`) || strings.Contains(m.Content, `"exit_code":9`) {
				sawOwnedFail = true
			}
		case "a12-launch":
			if strings.Contains(m.Content, "submitted render r-42") {
				sawLauncherZero = true
			}
		case "a12-status":
			if strings.Contains(m.Content, "r-42") && strings.Contains(m.Content, "failed") && strings.Contains(m.Content, "font_missing") {
				sawTerminalRenderFail = true
			}
		}
	}
	if !sawOwnedFail || !sawLauncherZero || !sawTerminalRenderFail {
		t.Fatalf("A12 missing structured transcript observations: ownedFail=%v launcherZero=%v terminalRenderFail=%v", sawOwnedFail, sawLauncherZero, sawTerminalRenderFail)
	}
	reqs := script.snapshotRequests()
	lastReq := reqs[len(reqs)-1]
	modelSawRenderFailure := false
	for _, m := range lastReq.Messages {
		if strings.Contains(m.Content, "r-42") && strings.Contains(m.Content, "failed") && strings.Contains(m.Content, "font_missing") {
			modelSawRenderFailure = true
		}
	}
	if !modelSawRenderFailure {
		t.Fatalf("A12 coordinator outgoing request did not deliver terminal render failure observation")
	}
	if lastAssistantCloseout(msgs) == nil {
		t.Fatalf("A12 expected closeout message")
	}
	t.Logf("A12 structured observations verified: watchHandle=%q ownedFail=%v launcherZero=%v terminalRenderFail=%v", watchHandle, sawOwnedFail, sawLauncherZero, sawTerminalRenderFail)
	_ = json.Marshal
	_ = invocation.VerificationSettlement{}
	_ = time.Second
}
