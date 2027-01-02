package command

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type captureSourceRuns struct {
	runs []tools.SourceRunCapture
}

func (c *captureSourceRuns) RecordSourceRunEvidence(_ context.Context, _ string, _ *api.Session, _ string, run tools.SourceRunCapture) {
	c.runs = append(c.runs, run)
}

type stubSessionOwner struct {
	sess *api.Session
}

func (s stubSessionOwner) Get(_ context.Context, _ string) (*api.Session, error) {
	return s.sess, nil
}

// TestDelayedVerificationHookReadErrorIsUnverifiable verifies that when
// delayedVerificationHook.settle cannot read the program's lost-failure facts,
// it settles the verdict as unverifiable rather than passed.
func TestDelayedVerificationHookReadErrorIsUnverifiable(t *testing.T) {
	cases := []struct {
		name     string
		recorder *invocation.SQLRecorder
	}{
		{name: "nil recorder", recorder: nil},
		{name: "unconfigured recorder", recorder: invocation.NewSQLRecorder(nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs := &captureSourceRuns{}
			toolCtx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "sess-1", ToolCallID: "call-1"},
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "r1", Label: "ws", Path: t.TempDir(), IsPrimary: true}},
					ActiveRootID: "r1",
				},
			}
			toolCtx.Execution.VerificationCheck = true
			paths, err := projectpaths.NewProgramPaths(t.Context(), nil, toolCtx, "")
			if err != nil {
				t.Fatalf("new program paths: %v", err)
			}
			status := 0
			hook := &delayedVerificationHook{
				run: &programRun{
					source: "go test ./...",
					tool:   "command",
					tc:     toolCtx,
				},
				paths:      paths,
				sources:    &checkSources{},
				checks:     &programChecks{},
				settler:    objective.Settler{Recorder: tc.recorder},
				sourceRuns: runs,
				sessions:   stubSessionOwner{sess: &api.Session{ID: "sess-1"}},
			}
			hook.settle(t.Context(), ProgramOutcome{ProgramID: "prog-1", Status: 0}, toolcontract.ProgramSettlement{
				State:  api.CommandProgramStateCompleted,
				Status: &status,
			})
			if len(runs.runs) != 1 {
				t.Fatalf("recorded %d source runs, want 1", len(runs.runs))
			}
			if got := runs.runs[0].Verdict; got != api.SourceVerdictUnverifiable {
				t.Fatalf("verdict = %q, want %q", got, api.SourceVerdictUnverifiable)
			}
		})
	}
}
