package workeradmission

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAStartWithoutAnAgentTypeNamesTheOnesOnOffer(t *testing.T) {
	roster := []string{"implementer", "repo-researcher"}
	ctx := toolpolicy.WithAgentRoster(t.Context(), &inject.AgentRoster{Declared: append([]string{"plan-writer"}, roster...), Effective: roster})
	_, err := TaskIdentityResolver{}.Resolve(ctx, "chat", map[string]any{"brief": map[string]any{"goal": "work", "done_when": []any{"done"}}})
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("refusal = %v", err)
	}
	if agents, _ := reject.Data["workflow_allowed_agents"].([]string); !slices.Equal(agents, roster) {
		t.Fatalf("agents = %v, want %v", reject.Data["workflow_allowed_agents"], roster)
	}
}

func TestObserveTaskDispatchReadsRosterHasFileReaderFromContext(t *testing.T) {
	sess := &api.Session{ID: "coord", ProjectID: "p1"}
	for _, tc := range []struct {
		name      string
		effective []string
		want      bool
	}{
		{"with_file_reader", []string{"implementer", "code-reviewer"}, true},
		{"without_file_reader", []string{"implementer", "web-researcher"}, false},
		{"no_roster_in_ctx", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.effective != nil {
				ctx = toolpolicy.WithAgentRoster(ctx, &inject.AgentRoster{Effective: tc.effective})
			}
			gc := oar.NewGuardContext()
			gc.Invocation.Tool = "task"
			identity := TaskIdentity{
				AgentType:       "implementer",
				MutationCapable: true,
				Scope:           api.TaskScope{Mode: api.TaskScopeModeRead},
			}
			if err := ObserveTaskDispatch(ctx, WorkerCycleGuardDeps{}, sess, identity, gc); err != nil {
				t.Fatalf("ObserveTaskDispatch: %v", err)
			}
			if gc.Workers.RosterHasFileReader != tc.want {
				t.Fatalf("RosterHasFileReader = %v, want %v", gc.Workers.RosterHasFileReader, tc.want)
			}
		})
	}
}
