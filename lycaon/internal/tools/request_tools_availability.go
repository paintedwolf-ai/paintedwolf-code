package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func (t requestTools) availability(ctx context.Context, tctx ToolContext, profileID string, plan toolsurface.Plan, constrained bool, name string) toolsurface.Availability {
	if _, registered := t.reg.Meta(name); !registered {
		return toolsurface.Unavailable
	}
	if plan.Addressable(name) {
		return plan.Availability(name)
	}
	if constrained && (plan.Compiled() || toolcontract.IsCatalog(name)) {
		return toolsurface.Unavailable
	}
	if t.deps.Boundary.ToolDeferred(profileID, name, tctx.Turn.ToolAccess) {
		return toolsurface.Deferred
	}
	if t.deps.Boundary.AssertToolAllowed(ctx, profileID, name, tctx.Turn.ToolAccess) == nil {
		return toolsurface.Immediate
	}
	return toolsurface.Unavailable
}

// namedReject is the refusal of a request for one exact tool that this chat's
// mode or missing folder rules out.
func (t requestTools) namedReject(tctx ToolContext, outcome turnload.RequestOutcome) *toolrejection.ToolReject {
	if len(outcome.Exact) != 1 {
		return nil
	}
	return t.chatReject(tctx, outcome.Exact[0])
}

// chatReject is the refusal a call of name would get for the chat's mode or
// missing folder, or nil. Only a chat's own steps hide tools without a folder;
// a worker's profile decides what it has.
func (t requestTools) chatReject(tctx ToolContext, name string) *toolrejection.ToolReject {
	meta, registered := t.reg.Meta(name)
	switch {
	case !registered:
		return nil
	case tctx.Source.AskMode && !AllowedInAsk(meta):
		return AskModeReject(name)
	case tctx.Turn.TurnSurfaceID != "" && len(tctx.Source.Roots) == 0 && toolscope.RequiresProjectRoots(name):
		return &toolrejection.ToolReject{Code: policycode.ProjectHasNoRoots, Data: map[string]any{"tool": name}}
	}
	return nil
}
