package usernotice

import (
	"slices"

	wire "github.com/lycaon/lycaon/pkg/api"
)

// ContextOpenTarget holds the file a notice offers to open.
const ContextOpenTarget = "open_target"

func (catalog *Catalog) HostError(code wire.NoticeCode, ctx map[string]any) wire.SessionHostError {
	host := wire.NewSessionHostError(code)
	copy := catalog.RenderWire(string(code), ctx)
	host.Title = copy.Title
	host.Message = copy.Message
	host.SuggestedAction = copy.SuggestedAction

	for _, action := range copy.Actions {
		host.Actions = append(host.Actions, wire.NoticeAction(action))
	}
	host.OpenTarget = OpenTarget(copy, ctx)

	if placement, ok := catalog.Placement(string(code), ctx); ok {
		host.Tier = wire.NoticeTier(placement.Tier)
		host.Scope = wire.NoticeScope(placement.Scope)
		host.Resolution = placement.ID
	}
	return host
}

// OpenTarget is the file a rendered open_file or create_overlay_format action targets.
func OpenTarget(copy NoticeCopy, ctx map[string]any) *wire.NavigationTarget {
	if !slices.Contains(copy.Actions, string(wire.NoticeActionOpenFile)) &&
		!slices.Contains(copy.Actions, string(wire.NoticeActionCreateOverlayFormat)) {
		return nil
	}
	target, _ := ctx[ContextOpenTarget].(*wire.NavigationTarget)
	return target
}

func ContinuationContext(reason string, action wire.ContinuationAction) map[string]any {
	return map[string]any{"reason": reason, "action": string(action)}
}
