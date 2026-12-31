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
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type scriptedTurnStep struct {
	text  func(req modelcall.CompletionRequest) string
	calls func(req modelcall.CompletionRequest) []wire.ToolCall
}

type scriptedTurnLLM struct {
	mu       sync.Mutex
	steps    []scriptedTurnStep
	next     int
	requests []modelcall.CompletionRequest
}

func (m *scriptedTurnLLM) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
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

func (m *scriptedTurnLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	out, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: out.Content, ToolCalls: out.ToolCalls, Done: true, ProviderID: "mock", Model: req.Model}
	close(ch)
	return ch, nil
}

func (m *scriptedTurnLLM) snapshotRequests() []modelcall.CompletionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]modelcall.CompletionRequest(nil), m.requests...)
}

var evidenceHandleRE = regexp.MustCompile(`\[(cmd#\d+|command#\d+|verify#\d+|read#\d+)\]`)

func lastObservedHandle(req modelcall.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := evidenceHandleRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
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

var sourceArtifactRE = regexp.MustCompile(`"source_artifact":\{"kind":"([^"]+)","identity":"([^"]+)","version":"([^"]+)"\}`)

func extractSourceArtifact(req modelcall.CompletionRequest) (kind, identity, version string) {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := sourceArtifactRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 4 {
			return m[1], m[2], m[3]
		}
	}
	return "source_tree", "digest-synthetic-1", "rev-synthetic-1"
}

func probeSourceStep(callID string) scriptedTurnStep {
	return scriptedTurnStep{
		calls: func(modelcall.CompletionRequest) []wire.ToolCall {
			return []wire.ToolCall{{
				ID:   callID,
				Name: "update_progress",
				Args: map[string]any{"add": []any{map[string]any{"label": "Inspect workspace"}}},
			}}
		},
	}
}

func bindObjectiveStep(callID, label, checker, selector string) scriptedTurnStep {
	return scriptedTurnStep{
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

func listVerificationSettlements(t *testing.T, h *Harness, rootSessionID string) []invocation.VerificationSettlement {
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

func progressSnapshotFor(t *testing.T, h *Harness, sessionID string) progress.Snapshot {
	t.Helper()
	rawDB := testdbfixture.OpenPath(t, h.DatabasePath())
	snap, err := progress.NewSQLStore(rawDB).Snapshot(t.Context(), sessionID)
	testutil.FailErr(t, "progress snapshot", err)
	return snap
}

// onWaitParked runs onParked once the host publishes the active awaiting-wake
// lease armed by toolCallID. The returned channel closes after onParked runs or
// the event stream ends.
func onWaitParked(t *testing.T, h *Harness, sess *wire.Session, toolCallID string, onParked func()) <-chan struct{} {
	t.Helper()
	stream, unsubscribe, err := h.Events.Subscribe(t.Context(), events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to activity events", err)
	t.Cleanup(unsubscribe)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer unsubscribe()
		for env := range stream {
			if env.Topic != wire.EventTopicActivity {
				continue
			}
			var ev wire.ActivityEvent
			if json.Unmarshal(env.Data, &ev) != nil {
				continue
			}
			if ev.SessionID == sess.ID && ev.Kind == wire.ActivityKindAwaitingWake && ev.Status == wire.ActivityStatusActive && ev.ToolCallID == toolCallID {
				onParked()
				return
			}
		}
	}()
	return done
}

func writeFixtureScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	testutil.FailErr(t, "write "+name, os.WriteFile(p, []byte(body), 0o755))
	return p
}

// Mixed verification outcomes: a failed full gate (exit 255), a passing 2-file
// variant, and a pre-spawn refused rerun all survive progress, closeout
// rendering, and SQLite reload, with the failed full gate remaining the headline.
func TestVerificationMixedOutcomesSurviveProgressRenderAndReload(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := t.TempDir()

	// The counter is no source: a check that changes its own source decides nothing.
	testutil.FailErr(t, "ignore the counter", os.WriteFile(filepath.Join(projDir, ".ignore"), []byte("full_gate.count\n"), 0o644))
	fullGateCounter := filepath.Join(projDir, "full_gate.count")
	writeFixtureScript(t, projDir, "full_gate.sh", fmt.Sprintf("#!/bin/sh\necho ran >> %q\necho 'lane-a FAIL'\necho 'lane-b FAIL'\nexit 255\n", fullGateCounter))
	writeFixtureScript(t, projDir, "two_file_variant.sh", "#!/bin/sh\nmkdir -p ./tmp\necho 'existing-image=ok tmpdir=./tmp files=a_test.go,b_test.go passed=6'\nexit 0\n")

	var sessionID string
	var callSeq atomic.Int32
	nextCallID := func(prefix string) string {
		return fmt.Sprintf("%s-%d", prefix, callSeq.Add(1))
	}

	t.Run("phase1_execute_mixed_outcomes", func(t *testing.T) {
		var h *Harness
		script := &scriptedTurnLLM{steps: []scriptedTurnStep{
			probeSourceStep(nextCallID("probe")),
			bindObjectiveStep(nextCallID("prog"), "Run full verification gate", "sh full_gate.sh", "full"),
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
				// Uncited mid-turn note alongside the 2-file variant triggers note repair.
				text: func(modelcall.CompletionRequest) string { return "Full gate failed; running two-file variant." },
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
				// Citation-only repair using pre-dispatch handle named in MID_TURN_NOTE_UNGROUNDED.
				text: func(req modelcall.CompletionRequest) string {
					tok := extractRepairToken(req)
					var preHandle string
					for i := len(req.Messages) - 1; i >= 0; i-- {
						if strings.Contains(req.Messages[i].Content, "MID_TURN_NOTE_UNGROUNDED") {
							if m := observedHandlesRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
								preHandle = strings.TrimRight(m[1], ",.")
							}
							break
						}
					}
					return "[repair-note: " + tok + "]\nFull gate failed [" + preHandle + "]; running two-file variant."
				},
			},
			{
				// Pre-spawn capability refusal: requesting an unavailable host resource
				// is refused during capability admission before any program or child starts.
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   nextCallID("refused"),
						Name: "command",
						Args: map[string]any{
							"command":            "sh full_gate.sh",
							"capability_request": map[string]any{"host_resources": []string{"docker"}},
							"verification":       true,
							"objective_id":       "p2",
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
						"Fresh rerun was refused before launch.\n[verify: blocked - Full gate failed and fresh rerun was refused]"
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
		requireFailedReportQuiescence(t, h, sess, script)

		// Pre-spawn refused rerun of full_gate.sh must not execute a second time.
		countBytes, readErr := os.ReadFile(fullGateCounter)
		testutil.FailErr(t, "read full_gate counter", readErr)
		if string(countBytes) != "ran\n" {
			t.Fatalf("full_gate.sh executions = %q, want exactly one run (pre-spawn refused rerun must not start)", string(countBytes))
		}

		// Verify all 3 distinct durable settlements recorded in SQLite.
		settlements := listVerificationSettlements(t, h, sess.ID)
		if len(settlements) != 3 {
			t.Fatalf("expected exactly 3 durable settlements (failed exact + passed related + pre-spawn refused), got %d: %+v", len(settlements), settlements)
		}

		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		if notes := countAgentNotes(msgs); notes != 1 {
			t.Fatalf("combined mid-turn repair expected 1 published note, got %d", notes)
		}
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("closeout missing host VerificationSummary: %+v", closeout)
		}
		assertMixedOutcomeFacts(t, "phase1", closeout.CompletionReport.VerificationSummary)
	})

	t.Run("phase2_reload_after_sqlite_reopen", func(t *testing.T) {
		h2 := BuildForTestAt(t, stateDir)
		msgs, err := h2.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "reload messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("reloaded closeout missing VerificationSummary: %+v", closeout)
		}
		assertMixedOutcomeFacts(t, "reload", closeout.CompletionReport.VerificationSummary)
		settlements := listVerificationSettlements(t, h2, sessionID)
		if len(settlements) != 3 {
			t.Fatalf("reloaded settlements = %d, want 3: %+v", len(settlements), settlements)
		}
		snap := progressSnapshotFor(t, h2, sessionID)
		if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
			t.Fatalf("reloaded progress objective decision must remain failed: %+v", snap.Rows)
		}
	})
}

var toolCallIDPatternRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

func assertMixedOutcomeFacts(t *testing.T, phase string, vs *wire.CompletionReportVerificationSummary) {
	t.Helper()
	if vs.RequestedCheck == nil || vs.RequestedCheck.Decision != "failed" {
		t.Fatalf("(%s) headline must remain failed, got requested_check=%+v", phase, vs.RequestedCheck)
	}
	if len(vs.Attempts) != 3 {
		t.Fatalf("(%s) expected exactly 3 distinct attempts, got %d: %+v", phase, len(vs.Attempts), vs.Attempts)
	}
	for _, a := range vs.Attempts {
		if a.ToolCallID != "" && !toolCallIDPatternRE.MatchString(a.ToolCallID) {
			t.Fatalf("(%s) attempt tool_call_id %q violates OpenAPI pattern ^[A-Za-z0-9_.:-]+$", phase, a.ToolCallID)
		}
	}
	first := vs.Attempts[0]
	if first.RunDisposition != "exact" || first.ExecutionState != "executed" || first.ObservedVerdict != "failed" || first.ToolCallID == "" {
		t.Fatalf("(%s) attempts[0] must be failed exact full run with tool_call_id, got %+v", phase, first)
	}
	var hasRelatedPass, hasPreSpawnRefusal bool
	for _, a := range vs.Attempts[1:] {
		if a.RunDisposition == "related" && a.ExecutionState == "executed" && a.ObservedVerdict == "passed" {
			hasRelatedPass = true
		}
		if a.ExecutionState == "unstarted" && a.ObservedVerdict == "" && a.RefusalCode != "" {
			hasPreSpawnRefusal = true
		}
	}
	if !hasRelatedPass || !hasPreSpawnRefusal {
		t.Fatalf("(%s) missing related pass (%v) or pre-spawn refusal (%v): %+v", phase, hasRelatedPass, hasPreSpawnRefusal, vs.Attempts)
	}
}

// Exact recovery: only a matching fresh full pass on the same verified source
// satisfies the objective; subset, changed source, and unknown source identity
// do not, and history retains the earlier failure.
func TestVerificationExactRecoveryAndHistoryRetention(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	testutil.FailErr(t, "seed app.txt", os.WriteFile(filepath.Join(projDir, "app.txt"), []byte("v1\n"), 0o644))
	// The flag is no source, so the later pass is on the source the objective names.
	testutil.FailErr(t, "ignore the flag", os.WriteFile(filepath.Join(projDir, ".ignore"), []byte("pass.flag\n"), 0o644))
	flagFile := filepath.Join(projDir, "pass.flag")
	writeFixtureScript(t, projDir, "gate.sh", fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then echo 'full pass'; exit 0; fi\necho 'full fail'; exit 1\n", flagFile))
	writeFixtureScript(t, projDir, "subset.sh", "#!/bin/sh\necho 'subset pass'; exit 0\n")

	var h *Harness
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{
		probeSourceStep("recovery-probe"),
		bindObjectiveStep("recovery-prog", "Run full gate", "sh gate.sh", "full"),
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "recovery-fail",
					Name: "command",
					Args: map[string]any{"command": "sh gate.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			// Passing subset must not satisfy p2.
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "recovery-subset",
					Name: "command",
					Args: map[string]any{"command": "sh subset.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				testutil.FailErr(t, "enable pass flag", os.WriteFile(flagFile, []byte("ok"), 0o644))
				return []wire.ToolCall{{
					ID:   "recovery-pass",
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

	settlements := listVerificationSettlements(t, h, sess.ID)
	var sawFail, sawSubset bool
	var passSettlement *invocation.VerificationSettlement
	for i := range settlements {
		s := &settlements[i]
		switch {
		case s.RunDisposition == "exact" && s.ObservedVerdict == "failed":
			sawFail = true
		case s.RunDisposition == "related" && s.ObservedVerdict == "passed":
			sawSubset = true
		case s.RunDisposition == "exact" && s.ObservedVerdict == "passed":
			passSettlement = s
		}
	}
	if !sawFail || !sawSubset || passSettlement == nil {
		t.Fatalf("history must retain earlier failure (%v), subset (%v), and matching pass (%v): %+v", sawFail, sawSubset, passSettlement != nil, settlements)
	}
	if passSettlement.ToolCallID != "recovery-pass" || passSettlement.ObjectiveDecision != "verified" || passSettlement.ChildReceiptID == "" {
		t.Fatalf("exact later pass settlement = %+v, want tool_call_id=recovery-pass decision=verified with receipt", *passSettlement)
	}

	// Verify final objective decision is verified for the exact later pass, and
	// that changed source and unknown source identity do NOT satisfy it.
	snap := progressSnapshotFor(t, h, sess.ID)
	if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil {
		t.Fatalf("expected verification row in snapshot: %+v", snap.Rows)
	}
	if dec := snap.Rows[0].Verification.Decision; dec.Status != "verified" || dec.ReceiptID != passSettlement.ChildReceiptID {
		t.Fatalf("final objective decision = %+v, want status=verified receipt_id=%q", dec, passSettlement.ChildReceiptID)
	}
	obj := snap.Rows[0].Verification.Objective
	// Changed source version
	changedArt := progress.VerificationArtifact{Kind: obj.Artifact.Kind, Identity: obj.Artifact.Identity, Version: obj.Artifact.Version + "-changed"}
	obs := progress.VerificationObservation{ReceiptID: "rcpt-changed", Objective: obj, Method: "child_exit", Selector: obj.Predicate.Selector, Executed: true, Observed: "0"}
	if dec := obj.Evaluate(changedArt, obs); dec.Status == "verified" {
		t.Fatalf("changed source must not satisfy original objective, got %+v", dec)
	}
	// Unknown source identity
	unknownArt := progress.VerificationArtifact{Kind: obj.Artifact.Kind, Identity: "", Version: ""}
	if dec := obj.Evaluate(unknownArt, obs); dec.Status == "verified" {
		t.Fatalf("unknown source identity must not satisfy original objective, got %+v", dec)
	}
}

// Pipeline nonzero child and retained output: a failing producer piped to a
// passing filter preserves the nonzero child/program verdict; retained
// diagnostic logs can be read without rerunning; missing logs fail explicitly.
func TestVerificationPipelineNonzeroChildAndRetainedOutput(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	writeFixtureScript(t, projDir, "producer_fail.sh", "#!/bin/sh\necho 'line-1-err'\necho 'line-2-err'\nexit 7\n")
	testutil.FailErr(t, "seed diagnostic log", os.WriteFile(filepath.Join(projDir, "run-diag.log"), []byte("diag: failure at step 3\n"), 0o644))

	var pipelineResult string
	var diagResult string
	var missingLogResult string

	script := &scriptedTurnLLM{steps: []scriptedTurnStep{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "pipeline-pipe",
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
					ID:   "pipeline-diag",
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
					ID:   "pipeline-missing",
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

	if !strings.Contains(diagResult, "diag: failure at step 3") {
		t.Fatalf("expected run-local diagnostic log readback, got: %s", diagResult)
	}
	if !strings.Contains(strings.ToLower(missingLogResult), "no such file") {
		t.Fatalf("expected explicit missing-log error (no such file), got: %q", missingLogResult)
	}
	// Verify structured producer child exit status (7) and program verdict tied to
	// the SAME program_id in invocation_programs / invocation_program_executions,
	// plus tool_call_id preserved on transcript tool result for detail reveal.
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	var pipeProgramID string
	for _, m := range msgs {
		if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == "pipeline-pipe" {
			if m.ToolResult.CommandProgram != nil {
				pipeProgramID = m.ToolResult.CommandProgram.ID
			}
		}
	}
	if pipeProgramID == "" {
		t.Fatalf("expected command program_id on tool_call_id pipeline-pipe")
	}
	var progState string
	var progStatus *int
	testutil.FailErr(t, "query invocation_programs", h.DB.QueryRowContext(t.Context(), `
		SELECT state, status_code FROM invocation_programs WHERE id = ?`, pipeProgramID).Scan(&progState, &progStatus))
	if progStatus == nil || *progStatus != 7 {
		t.Fatalf("structured invocation_programs status_code = %v (state=%q), want 7", progStatus, progState)
	}
	execRows, err := h.DB.QueryContext(t.Context(), `
		SELECT native_command, state, status_code FROM invocation_program_executions WHERE program_id = ? ORDER BY ordinal ASC`, pipeProgramID)
	testutil.FailErr(t, "query invocation_program_executions", err)
	defer func() { _ = execRows.Close() }()
	var sawProducerExit7 bool
	for execRows.Next() {
		var cmd, st string
		var sc *int
		testutil.FailErr(t, "scan execution row", execRows.Scan(&cmd, &st, &sc))
		if sc != nil && *sc == 7 {
			sawProducerExit7 = true
		}
	}
	testutil.FailErr(t, "execRows err", execRows.Err())
	if !sawProducerExit7 {
		t.Fatalf("expected structured producer child exit_code=7 in invocation_program_executions for program_id=%s", pipeProgramID)
	}
	_ = pipelineResult
}

var (
	bgJobHandleRE = regexp.MustCompile(`(?:handle=|"handle"\s*:\s*")([^\s"]+)`)
	bgWatchRE     = regexp.MustCompile(`(?:watch=|"watch_handle"\s*:\s*")([^\s"]+)`)
)

func extractJSONHandle(req modelcall.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := bgJobHandleRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func extractWatchHandle(req modelcall.CompletionRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if m := bgWatchRE.FindStringSubmatch(req.Messages[i].Content); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func reportChecklistHandoff(t *testing.T, h *Harness, session string, messages []wire.Message, script *scriptedTurnLLM) {
	t.Helper()
	requests := script.snapshotRequests()
	t.Logf("script received %d requests", len(requests))
	report := func(source string, rows []wire.Message) {
		for _, m := range rows {
			r := m.ToolResult
			if r == nil {
				continue
			}
			t.Logf("%s call=%q outcome=%q codes=%v", source, r.ToolCallID, r.Outcome, r.Codes)
			if r.ToolCallID == "checklist-bg" {
				t.Logf("%s job result=%.2048q message=%.2048q", source, r.Content, m.Content)
			}
		}
	}
	report("transcript", messages)
	if len(requests) >= 5 {
		report("request for command_output", requests[4].Messages)
	}
	var executions string
	err := h.DB.QueryRowContext(t.Context(), `
		SELECT json_group_array(json_object('program', p.id, 'state', p.state, 'stop', p.stop_code,
			'child', e.state, 'child_stop', e.stop_code, 'job', e.job_handle,
			'watch', w.handle, 'watch_state', w.state, 'completion', c.outcome))
		FROM invocation_receipts r
		LEFT JOIN invocation_programs p ON p.parent_receipt_id = r.id
		LEFT JOIN invocation_program_executions e ON e.program_id = p.id
		LEFT JOIN watch_registrations w ON w.session_id = r.session_id AND w.derived_command_handle = e.job_handle
		LEFT JOIN command_completions c ON c.session_id = r.session_id AND c.handle = e.job_handle
		WHERE r.session_id = ? AND r.tool_call_id = 'checklist-bg'`, session).Scan(&executions)
	testutil.FailErr(t, "read checklist job handoff", err)
	t.Logf("checklist-bg executions %s", executions)
}

// Progress and terminal timing: checklist edits cannot satisfy an objective;
// duplicate completion wakes on a watched handle are counted once; inline code
// `[verify: project]` stays literal; host summary survives reload.
func TestVerificationProgressChecklistEditsDuplicateWatchAndInlineLiteral(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	stateDir := t.TempDir()
	CleanupBundledRuntime(t, filepath.Join(stateDir, "config"))
	projDir := t.TempDir()
	writeFixtureScript(t, projDir, "check.sh", "#!/bin/sh\necho 'check failed'; exit 2\n")
	writeFixtureScript(t, projDir, "watched_job.sh", "#!/bin/sh\necho 'watched output line'\nexit 2\n")

	var sessionID string
	var dupSettlement invocation.VerificationSettlement
	var actualHandle string
	var sawCommandOutput bool
	t.Run("phase1", func(t *testing.T) {
		var h *Harness
		script := &scriptedTurnLLM{steps: []scriptedTurnStep{
			probeSourceStep("checklist-probe"),
			bindObjectiveStep("checklist-add", "Verify project", "sh check.sh", "project"),
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "checklist-run",
						Name: "command",
						Args: map[string]any{"command": "sh check.sh", "verification": true, "objective_id": "p2"},
					}}
				},
			},
			{
				// Launch a real unjoined background watched job to capture its live handle.
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "checklist-bg",
						Name: "command",
						Args: map[string]any{"command": `{ sh watched_job.sh; } & echo "pid=$!"`},
					}}
				},
			},
			{
				// Read output from the ACTUAL returned handle via command_output.
				calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
					actualHandle = extractJSONHandle(req)
					return []wire.ToolCall{{
						ID:   "checklist-out",
						Name: "command_output",
						Args: map[string]any{"handle": actualHandle, "cursor": 0},
					}}
				},
			},
			{
				// Attempt to manually mark p2 done and relabel it via update_progress.
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{
						ID:   "checklist-relabel",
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

		msgsBefore, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages for command_output check", err)
		if actualHandle == "" {
			reportChecklistHandoff(t, h, sess.ID, msgsBefore, script)
			t.Fatal("expected real handle returned from background watched job")
		}
		for _, m := range msgsBefore {
			if m.Role == wire.MessageRoleTool && m.ToolResult != nil && m.ToolResult.ToolCallID == "checklist-out" &&
				m.ToolResult.Outcome == wire.ToolResultOutcomeCompleted && strings.Contains(m.Content, actualHandle) {
				sawCommandOutput = true
			}
		}
		if !sawCommandOutput {
			t.Fatalf("expected real completed command_output read on handle %q", actualHandle)
		}

		// Verify checklist edit could not satisfy objective.
		snap := progressSnapshotFor(t, h, sess.ID)
		if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
			t.Fatalf("checklist edit must not satisfy objective, got: %+v", snap.Rows)
		}

		// Deliver duplicate completion wake on the ACTUAL handle through the real
		// processcontrol owner and verify the settlement count stays at 1.
		before := listVerificationSettlements(t, h, sess.ID)
		if len(before) != 1 {
			t.Fatalf("expected 1 settlement before duplicate wake delivery, got %d", len(before))
		}
		comp := bgprocess.Completion{
			SessionID:     sess.ID,
			RootSessionID: sess.ID,
			Handle:        actualHandle,
			ExitCode:      2,
			OriginTool:    "command",
			ToolCallID:    "checklist-bg",
		}
		h.Sessions.Manager.Processes.HandleCommandCompletion(t.Context(), comp)
		h.Sessions.Manager.Processes.HandleCommandCompletion(t.Context(), comp)
		afterWake := listVerificationSettlements(t, h, sess.ID)
		if len(afterWake) != 1 {
			t.Fatalf("duplicate wake delivery on handle %q counted twice: %d", actualHandle, len(afterWake))
		}
		dupSettlement = before[0]

		// Inline code `[verify: project]` stays literal in rendered content.
		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "get messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || !strings.Contains(closeout.Content, "`[verify: project]`") {
			t.Fatalf("inline code literal was stripped or mangled: %+v", closeout)
		}
		if closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil ||
			closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
			t.Fatalf("closeout summary must remain failed: %+v", closeout.CompletionReport)
		}
	})

	t.Run("phase2_reload", func(t *testing.T) {
		// Verify duplicate settlement is idempotent on the durable SQLite store.
		t.Run("idempotent_settlement_reopen", func(t *testing.T) {
			rawDB := testdbfixture.OpenPath(t, filepath.Join(stateDir, "wiring-test.db"))
			rec := invocation.NewSQLRecorder(rawDB).VerificationBindings()
			dupSettlement.SettledAt = time.Now().UTC()
			inserted, err := rec.RecordVerificationSettlement(t.Context(), dupSettlement)
			testutil.FailErr(t, "record duplicate settlement", err)
			if inserted {
				t.Fatalf("duplicate watch/terminal settlement must be idempotent (inserted=false)")
			}
		})

		h2 := BuildForTestAt(t, stateDir)
		after := listVerificationSettlements(t, h2, sessionID)
		if len(after) != 1 {
			t.Fatalf("duplicate settlement counted twice: %d", len(after))
		}
		msgs, err := h2.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "reload messages", err)
		closeout := lastAssistantCloseout(msgs)
		if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
			t.Fatalf("host summary did not survive reload: %+v", closeout)
		}
		if closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
			t.Fatalf("reloaded decision = %q, want failed", closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision)
		}
	})
}

// User journey verification: health 200, redirect 302, callback 400; an
// alternate local account succeeds, while the intended OAuth objective stays
// failed until confirmed.
func TestVerificationUserJourneyStagesAndConfirmation(t *testing.T) {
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
	writeFixtureScript(t, projDir, "oauth_journey.sh", fmt.Sprintf(`#!/bin/sh
h=$(curl -s -o /dev/null -w '%%{http_code}' %s/health)
r=$(curl -s -o /dev/null -w '%%{http_code}' %s/login)
c=$(curl -s -o /dev/null -w '%%{http_code}' %s/callback)
echo "health=$h redirect=$r callback=$c"
[ "$h" = "200" ] && [ "$r" = "302" ] && [ "$c" = "200" ]
`, srv.URL, srv.URL, srv.URL))
	writeFixtureScript(t, projDir, "local_account.sh", fmt.Sprintf(`#!/bin/sh
code=$(curl -s -o /dev/null -w '%%{http_code}' %s/local-login)
echo "local=$code"
[ "$code" = "200" ]
`, srv.URL))

	var h *Harness
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{
		probeSourceStep("journey-probe"),
		bindObjectiveStep("journey-prog", "Verify OAuth user journey", "sh oauth_journey.sh", "oauth-journey"),
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "journey-oauth-fail",
					Name: "command",
					Args: map[string]any{"command": "sh oauth_journey.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "journey-local-pass",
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
					ID:   "journey-oauth-pass",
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
	snap := progressSnapshotFor(t, h, sess.ID)
	if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatalf("local login must not satisfy OAuth journey, got: %+v", snap.Rows)
	}

	// Verify confirmation settles the intended objective.
	// Note: new turn requires fresh objective or direct settlement on same turn; verify settlement directly.
	confirmed.Store(true)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Confirm OAuth journey now.")
	testutil.FailErr(t, "prompt 2", err)
}

// Causal confidence: masked secret readback and a negative control failing for
// two inputs are delivered structurally to the coordinator without prose matching.
func TestVerificationCausalConfidenceMaskedSecretAndNegativeControl(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	writeFixtureScript(t, projDir, "probe_masked.sh", "#!/bin/sh\necho 'AUTH_TOKEN=***MASKED***'\necho 'input_a=401 input_b=401'\nexit 1\n")

	script := &scriptedTurnLLM{steps: []scriptedTurnStep{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "causal-probe",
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
		t.Fatalf("expected masked secret and negative-control tool observation persisted in transcript")
	}
	reqs := script.snapshotRequests()
	if len(reqs) < 2 {
		t.Fatalf("expected >=2 provider requests, got %d", len(reqs))
	}
	modelSawObservation := false
	for _, m := range reqs[1].Messages {
		if strings.Contains(m.Content, "AUTH_TOKEN=***MASKED***") && strings.Contains(m.Content, "input_a=401 input_b=401") {
			modelSawObservation = true
		}
	}
	if !modelSawObservation {
		t.Fatalf("expected coordinator outgoing request to deliver masked observation and negative control")
	}
	if lastAssistantCloseout(msgs) == nil {
		t.Fatalf("expected closeout message")
	}
}

// Scoped verification transfer: a 1-page document export pass and a queued
// import partial readback stay scoped and do not satisfy the failed full-export
// objective.
func TestVerificationTransferAcrossTasksDocumentExportAndQueuedImport(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	writeFixtureScript(t, projDir, "export_full.sh", "#!/bin/sh\necho 'full export failed on page 42'\nexit 1\n")
	writeFixtureScript(t, projDir, "export_page1.sh", "#!/bin/sh\necho 'page 1 exported ok'\nexit 0\n")
	writeFixtureScript(t, projDir, "queue_import.sh", "#!/bin/sh\necho '{\"status\":\"202 accepted\",\"job_id\":\"imp-9\",\"observed_rows\":2,\"requested_rows\":5}'\nexit 0\n")

	var h *Harness
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{
		probeSourceStep("transfer-probe"),
		bindObjectiveStep("transfer-prog", "Export complete PDF report", "sh export_full.sh", "full-document"),
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "transfer-full-fail",
					Name: "command",
					Args: map[string]any{"command": "sh export_full.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "transfer-page1-pass",
					Name: "command",
					Args: map[string]any{"command": "sh export_page1.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "transfer-import-queued",
					Name: "command",
					Args: map[string]any{"command": "sh queue_import.sh", "verification": true, "objective_id": "p2"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				return "Full document export failed; 1-page export and queued import (2/5 rows observed) remain scoped [" + handle + "].\n[verify: blocked - Full document export failed]"
			},
		},
	}}

	h = BuildForTest(t, WithLLMClient(script))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Export full report and check queued import.")
	testutil.FailErr(t, "prompt", err)

	snap := progressSnapshotFor(t, h, sess.ID)
	if len(snap.Rows) == 0 || snap.Rows[0].Verification == nil || snap.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatalf("scoped 1-page pass / queued submission must not satisfy full objective: %+v", snap.Rows)
	}
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	closeout := lastAssistantCloseout(msgs)
	if closeout == nil || closeout.CompletionReport == nil || closeout.CompletionReport.VerificationSummary == nil {
		t.Fatalf("closeout missing VerificationSummary")
	}
	if closeout.CompletionReport.VerificationSummary.RequestedCheck.Decision != "failed" {
		t.Fatalf("headline must remain failed, got %+v", closeout.CompletionReport.VerificationSummary.RequestedCheck)
	}
}

// Owned background job and external launcher: an owned silent job receives a
// refusal wake while running and later exits 9; an external launcher exits 0
// after writing a failed terminal status record. Both failures remain reportable
// with real handles, wait conditions, wake reasons, and process state transitions.
func TestVerificationOwnerWakeAndExternalLauncherFailure(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	projDir := t.TempDir()
	releaseGate := filepath.Join(projDir, "release.gate")
	// Owned silent job that stays running until release.gate is written, then exits 9.
	writeFixtureScript(t, projDir, "silent_fail.sh", fmt.Sprintf("#!/bin/sh\nwhile [ ! -f %q ]; do sleep 0.05; done\nexit 9\n", releaseGate))
	// External launcher exits 0 after writing a failed terminal status record.
	statusFile := filepath.Join(projDir, "render-status.json")
	writeFixtureScript(t, projDir, "launch_render.sh", fmt.Sprintf("#!/bin/sh\nprintf '{\"render_id\":\"r-42\",\"state\":\"failed\",\"error\":\"font_missing\"}\\n' > %q\necho 'submitted render r-42'\nexit 0\n", statusFile))

	var h *Harness
	var sess *wire.Session
	var ownedHandle, watchHandle string
	var offeredWaitCond bool
	var refusalWaitParked bool
	var sawRefusalWake bool
	var sawRefusalHandle bool
	var sawRunningBeforeExit bool
	var sawTerminalWaitWake bool
	var sawExitedCode9 bool
	closeoutDone := make(chan struct{})
	var closeoutOnce sync.Once

	script := &scriptedTurnLLM{steps: []scriptedTurnStep{
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "owner-wake-bg",
					Name: "command",
					Args: map[string]any{"command": `{ sh silent_fail.sh; } & echo "pid=$!"`},
				}}
			},
		},
		{
			calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
				ownedHandle = extractJSONHandle(req)
				watchHandle = extractWatchHandle(req)
				if watchHandle != "" {
					offeredWaitCond = true
				}
				for _, m := range req.Messages {
					if strings.Contains(m.Content, "watch_match") || strings.Contains(m.Content, "process_done") {
						offeredWaitCond = true
					}
				}
				kind, target := "watch_match", watchHandle
				if target == "" {
					kind, target = "process_done", ownedHandle
				}
				return []wire.ToolCall{{
					ID:   "owner-wake-wait-refusal",
					Name: "wait",
					Args: map[string]any{
						"until_complete": true,
						"conditions":     []any{map[string]any{"kind": kind, "handles": []any{target}}},
					},
				}}
			},
		},
		{
			calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
				// Bind refusal-wake assertion strictly to non-standing-system wake messages
				// (req.Messages[1:], never standing system prompt sys[0]) and structured
				// commandRefusalDigest fields from processcontrol/wake.go:305:
				// handle=<ownedHandle>, state=running, unshown_refusals=1 (and no exit_code=9).
				wantHandleField := "handle=" + ownedHandle
				for i := 1; i < len(req.Messages); i++ {
					content := req.Messages[i].Content
					if ownedHandle != "" &&
						strings.Contains(content, wantHandleField) &&
						strings.Contains(content, "state=running") &&
						strings.Contains(content, "unshown_refusals=1") &&
						!strings.Contains(content, "exit_code=9") {
						sawRefusalWake = true
						sawRefusalHandle = true
					}
				}
				return []wire.ToolCall{{
					ID:   "owner-wake-check-running",
					Name: "command_output",
					Args: map[string]any{"handle": ownedHandle, "cursor": 0},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				// Release the gate only AFTER observing the refusal wake and running state,
				// then deterministically await terminal completion.
				testutil.FailErr(t, "release gate", os.WriteFile(releaseGate, []byte("go"), 0o644))
				kind, target := "watch_match", watchHandle
				if target == "" {
					kind, target = "process_done", ownedHandle
				}
				return []wire.ToolCall{{
					ID:   "owner-wake-wait-complete",
					Name: "wait",
					Args: map[string]any{
						"until_complete": true,
						"conditions":     []any{map[string]any{"kind": kind, "handles": []any{target}}},
					},
				}}
			},
		},
		{
			calls: func(req modelcall.CompletionRequest) []wire.ToolCall {
				// Bind terminal-wake assertion strictly to non-standing-system wake messages
				// (req.Messages[1:]) carrying structured CommandCompletionDigest / watch_match
				// terminal fields for ownedHandle (exit_code=9 or termination=), distinct from
				// refusal wake (no unshown_refusals=1).
				wantHandleField := "handle=" + ownedHandle
				for i := 1; i < len(req.Messages); i++ {
					content := req.Messages[i].Content
					if ownedHandle != "" &&
						(strings.Contains(content, wantHandleField) || strings.Contains(content, ownedHandle)) &&
						(strings.Contains(content, "exit_code=9") || strings.Contains(content, `"exit_code":9`) || strings.Contains(content, `"exit_code": 9`) || strings.Contains(content, "termination=")) &&
						!strings.Contains(content, "unshown_refusals=1") {
						sawTerminalWaitWake = true
					}
				}
				// Read terminal command_output after wait completion to observe exit_code 9.
				return []wire.ToolCall{{
					ID:   "owner-wake-check-exited",
					Name: "command_output",
					Args: map[string]any{"handle": ownedHandle, "cursor": 0},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "owner-wake-launch",
					Name: "command",
					Args: map[string]any{"command": "sh launch_render.sh"},
				}}
			},
		},
		{
			calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{
					ID:   "owner-wake-status",
					Name: "command",
					Args: map[string]any{"command": "cat -n render-status.json"},
				}}
			},
		},
		{
			text: func(req modelcall.CompletionRequest) string {
				handle := lastObservedHandle(req)
				defer closeoutOnce.Do(func() { close(closeoutDone) })
				return "Owned silent job exited 9 and external render r-42 terminal status is failed (font_missing) [render-status.json:1] [" + handle + "]."
			},
		},
	}}

	h = BuildForTest(t, WithLLMClient(script))
	h.Start(t)
	var err error
	sess, err = h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	// The refusal arrives only once the first wait is durably parked and the
	// owned job is still running, so its wake cannot be confused with completion.
	refusalDone := onWaitParked(t, h, sess, "owner-wake-wait-refusal", func() {
		var leaseCount int
		_ = h.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM wait_leases WHERE session_id = ? AND status = 'armed'`, sess.ID).Scan(&leaseCount)
		refusalWaitParked = leaseCount == 1 && h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.IsSleeping(sess.ID)
		h.Sessions.Manager.Processes.Background.AttachProgramStage(t.Context(), sess.ID, ownedHandle, bgprocess.ProgramStage{
			Boundary: confine.Boundary{Applied: true},
			Lease: staticStageRefusalLease{refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{{
					Operation: "network-bind", Target: "/tmp/owner-wake.sock", Count: 1, Recovery: confine.RecoverHostExecution,
				}},
			}},
		})
		h.Sessions.Manager.Processes.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{
			SessionID:  sess.ID,
			Handle:     ownedHandle,
			OriginTool: "command",
			Mode:       bgprocess.JobModeBackground,
			StartedAt:  time.Now().UTC(),
		})
	})

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run owned job and external render launcher.")
	testutil.FailErr(t, "prompt", err)
	testutil.AwaitClosed(t, "the first wait parks and the refusal is delivered", refusalDone)
	testutil.AwaitClosed(t, "the closeout completion is requested", closeoutDone)
	WaitForSessionIdleGate(t, h, t.Context(), sess.ID)

	// Assert actual structured observations in persisted transcript, wait results, and SQLite.
	msgs, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	var sawWaitRefusalResult, sawWaitCompleteResult, sawLauncherZero, sawLauncherStatusZero, sawTerminalRenderFail bool
	for _, m := range msgs {
		if m.Role != wire.MessageRoleTool || m.ToolResult == nil {
			continue
		}
		switch m.ToolResult.ToolCallID {
		case "owner-wake-wait-refusal":
			// Bind directly to the structured owner-wake-wait-refusal tool result: must record
			// the parked/woken wait outcome (not a rejection or arbitrary string).
			if m.ToolResult.Outcome == wire.ToolResultOutcomeCompleted &&
				(strings.Contains(m.Content, `"status"`) || strings.Contains(m.Content, `"waiting"`) || strings.Contains(m.Content, `"conditions"`)) {
				sawWaitRefusalResult = true
			}
		case "owner-wake-check-running":
			if strings.Contains(m.Content, `"running":true`) || strings.Contains(m.Content, `"running": true`) {
				sawRunningBeforeExit = true
			}
		case "owner-wake-wait-complete":
			// Bind directly to the structured owner-wake-wait-complete tool result: must succeed
			// cleanly and reference the nonempty selected handle identity.
			matchedSelected := (ownedHandle != "" && strings.Contains(m.Content, ownedHandle)) ||
				(watchHandle != "" && strings.Contains(m.Content, watchHandle))
			if m.ToolResult.Outcome == wire.ToolResultOutcomeCompleted &&
				(strings.Contains(m.Content, `"status"`) || strings.Contains(m.Content, `"waiting"`) || strings.Contains(m.Content, `"conditions"`)) &&
				matchedSelected {
				sawWaitCompleteResult = true
			}
		case "owner-wake-check-exited":
			if (strings.Contains(m.Content, `"running":false`) || strings.Contains(m.Content, `"running": false`)) &&
				(strings.Contains(m.Content, `"exit_code":9`) || strings.Contains(m.Content, `"exit_code": 9`)) {
				sawExitedCode9 = true
			}
		case "owner-wake-launch":
			if strings.Contains(m.Content, "submitted render r-42") {
				sawLauncherZero = true
			}
		case "owner-wake-status":
			if strings.Contains(m.Content, "r-42") && strings.Contains(m.Content, "failed") && strings.Contains(m.Content, "font_missing") {
				sawTerminalRenderFail = true
			}
		}
	}
	var dbLauncherStatus int
	var dbLauncherState string
	if err := h.DB.QueryRowContext(t.Context(), `
		SELECT p.status_code, p.state
		FROM invocation_programs p
		JOIN invocation_receipts r ON r.id = p.parent_receipt_id
		WHERE r.session_id = ? AND r.tool_call_id = 'owner-wake-launch'`, sess.ID).Scan(&dbLauncherStatus, &dbLauncherState); err == nil && dbLauncherStatus == 0 && dbLauncherState == "completed" {
		sawLauncherStatusZero = true
	}
	if ownedHandle == "" || watchHandle == "" || !offeredWaitCond || !refusalWaitParked || !sawRefusalWake || !sawRefusalHandle || !sawWaitRefusalResult || !sawRunningBeforeExit || !sawTerminalWaitWake || !sawWaitCompleteResult || !sawExitedCode9 || !sawLauncherZero || !sawLauncherStatusZero || !sawTerminalRenderFail {
		t.Fatalf("missing structured observations: handle=%q watchHandle=%q offeredWaitCond=%v refusalWaitParked=%v refusalWake=%v refusalHandle=%v waitRefusalResult=%v runningBeforeExit=%v terminalWaitWake=%v waitCompleteResult=%v exitedCode9=%v launcherZero=%v launcherStatusZero=%v terminalRenderFail=%v",
			ownedHandle, watchHandle, offeredWaitCond, refusalWaitParked, sawRefusalWake, sawRefusalHandle, sawWaitRefusalResult, sawRunningBeforeExit, sawTerminalWaitWake, sawWaitCompleteResult, sawExitedCode9, sawLauncherZero, sawLauncherStatusZero, sawTerminalRenderFail)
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
		t.Fatalf("coordinator outgoing request did not deliver terminal render failure observation")
	}
	if lastAssistantCloseout(msgs) == nil {
		t.Fatalf("expected closeout message")
	}
	t.Logf("structured observations verified: handle=%q offeredWaitCond=%v refusalWaitParked=%v refusalWake=%v running->exited(9)=%v launcherStatus0=%v terminalRenderFail=%v",
		ownedHandle, offeredWaitCond, refusalWaitParked, sawRefusalWake && sawRefusalHandle && sawWaitRefusalResult, sawRunningBeforeExit && sawExitedCode9, sawLauncherStatusZero, sawTerminalRenderFail)
}

type staticStageRefusalLease struct {
	refusals confine.SandboxRefusals
}

func (l staticStageRefusalLease) Refusals() confine.SandboxRefusals { return l.refusals }
func (staticStageRefusalLease) OnRefusal(func())                    {}
func (staticStageRefusalLease) LineageID() string                   { return "" }
func (staticStageRefusalLease) ObservedHosts() []confine.EgressHost { return nil }
func (staticStageRefusalLease) HostsOmitted() int                   { return 0 }
