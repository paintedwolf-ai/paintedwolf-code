package phases

import (
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

func TestAskPhaseRefusalStatesTheKnownFacts(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want map[string]any
	}{
		{
			name: "blocked transition",
			err:  &askPhaseBlockedError{WorkflowID: "fixture", Phase: "survey", TargetPhase: "edit"},
			want: map[string]any{"workflow_id": "fixture", "phase": "survey", "requested": "edit"},
		},
		{
			name: "ambient phase",
			err:  &askPhaseBlockedError{WorkflowID: "fixture", Phase: "survey"},
			want: map[string]any{"workflow_id": "fixture", "phase": "survey"},
		},
		{
			name: "generic refusal",
			err:  runstate.ErrAskWorkflowRequiresAgent,
			want: map[string]any{"phase": "survey"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject := toolrejection.AsToolReject(askPhaseRefusal(tc.err, map[string]any{"phase": "survey"}))
			if reject == nil || reject.Code != policycode.SessionAskModeWorkflowRequiresAgent || !maps.Equal(reject.Data, tc.want) {
				t.Fatalf("Ask workflow refusal = %+v, want data %v", reject, tc.want)
			}
		})
	}
}
