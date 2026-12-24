package promptsource

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubRunContextSessions struct {
	sess *api.Session
}

func (s stubRunContextSessions) Get(context.Context, string) (*api.Session, error) {
	return s.sess, nil
}

func (s stubRunContextSessions) ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error) {
	return store.RootAuthority{}, nil
}

type stubBatchWorkflowVars struct {
	vars map[string]any
}

func (s stubBatchWorkflowVars) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return s.vars, nil
}

type countingProgressReader struct {
	calls int
}

func (c *countingProgressReader) Snapshot(context.Context, string) (progress.Snapshot, error) {
	c.calls++
	return progress.Snapshot{}, nil
}

type countingRevisionVerification struct {
	revisionCalls int
	gateCalls     int
}

func (c *countingRevisionVerification) WorkflowGateState(context.Context, *api.Session, []api.Message) (bool, bool, bool, bool) {
	c.gateCalls++
	return false, false, false, false
}

func (c *countingRevisionVerification) SourceVerifyCommand(context.Context, string) (string, error) {
	return "", nil
}

func (c *countingRevisionVerification) Revision(context.Context, string) (string, string) {
	c.revisionCalls++
	return "rev-1", "digest-1"
}

func (c *countingRevisionVerification) SourceEvidenceRoot(context.Context, *api.Session) string {
	return "/tmp/repo"
}

func TestRunContextProjectsBatchWithoutTriggeringRevisionOrProgress(t *testing.T) {
	sess := &api.Session{ID: "sess-batch-read"}
	sessions := stubRunContextSessions{sess: sess}
	transcript := &countingTranscript{}
	prog := &countingProgressReader{}
	ver := &countingRevisionVerification{}
	wfVars := stubBatchWorkflowVars{
		vars: map[string]any{
			"coordinator_batch": map[string]any{
				"phase": batch.PhaseDispatch,
				"seq":   3,
			},
		},
	}

	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		SessionStore:    sessions,
		TranscriptStore: transcript,
		Workflows:       wfVars,
		Progress:        prog,
		Verification:    ver,
	})
	ctxSrc := &Context{
		Sessions:    sessions,
		Frame:       stubFrame{agents: []string{"implementer"}},
		WorkerState: state,
	}

	runCtx, err := ctxSrc.RunContext(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("RunContext: %v", err)
	}
	if runCtx.BatchPhase != "dispatch" || runCtx.BatchSeq != 3 {
		t.Fatalf("RunContext batch = (%q, %d), want (\"dispatch\", 3)", runCtx.BatchPhase, runCtx.BatchSeq)
	}
	if prog.calls != 0 || ver.revisionCalls != 0 || ver.gateCalls != 0 || transcript.reads != 0 {
		t.Fatalf("RunContext triggered read-side effects: progress=%d revision=%d gate=%d transcript=%d, want all 0",
			prog.calls, ver.revisionCalls, ver.gateCalls, transcript.reads)
	}

	// Control: full turn-path ForSession still evaluates progress and verification revision.
	_ = state.ForSession(t.Context(), sess)
	if prog.calls == 0 || ver.revisionCalls == 0 {
		t.Fatalf("ForSession control did not evaluate progress/revision: progress=%d revision=%d", prog.calls, ver.revisionCalls)
	}
}
