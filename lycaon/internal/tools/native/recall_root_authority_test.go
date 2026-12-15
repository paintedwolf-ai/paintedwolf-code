package native

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestRecallViewReachMatchesRecordRootAuthority(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	auth := TurnReachRecordAuthorizer(reg)
	grants := make(map[string]bool)
	for view := range reg.RegisteredViewOperations() {
		grants[view] = true
	}
	for _, state := range []struct {
		name           string
		count          int
		known, allowed bool
	}{
		{"attached", 1, true, true}, {"rootless", 0, true, false}, {"unknown", 1, false, false},
	} {
		t.Run(state.name, func(t *testing.T) {
			tc := tools.ToolContext{Turn: tools.InvocationTurn{
				TurnOfferedToolNames: []string{"recall"},
				TurnToolPlan:         toolsurface.Compile([]string{"recall"}, nil),
				RecallViewGrants:     grants, TurnRootCountKnown: state.known, TurnRootCount: state.count,
			}}
			reach := tools.TurnReach(tc)
			ctx := WithRecallToolContext(toolreach.WithRequest(t.Context(), reach), tc)
			for view := range grants {
				suggested, allowed := reach.RecallViewAllowed(view), auth(ctx, recall.Caller{}, view)
				if allowed != state.allowed || suggested != allowed {
					t.Errorf("%s suggested=%v allowed=%v, want both %v", view, suggested, allowed, state.allowed)
				}
			}
		})
	}
}
