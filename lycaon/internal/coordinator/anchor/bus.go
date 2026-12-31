package anchor

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// Bus queues catalog-backed coordinator guidance.
type Bus struct {
	kicks    *kick.KickEngine
	registry *Registry
	sessions SessionLookup
}

// NewBus creates an inform bus.
func NewBus(kicks *kick.KickEngine) *Bus {
	b := &Bus{kicks: kicks, registry: DefaultRegistry(), sessions: noSessions}
	b.bindKickHintLookup()
	return b
}

// SetRegistry attaches the Binding registry used for template resolution.
func (b *Bus) SetRegistry(r *Registry) {
	if b != nil {
		b.registry = r
		b.bindKickHintLookup()
	}
}

func (b *Bus) bindKickHintLookup() {
	if b == nil || b.kicks == nil {
		return
	}
	b.kicks.SetStemHintResolver(func(ctx context.Context, sessionID, stem string) (string, bool, bool) {
		reg := b.registryFor(ctx, sessionID)
		if reg == nil {
			return "", false, false
		}
		return reg.RenderHintByStem(stem)
	})
}

// Registry returns the active binding registry.
func (b *Bus) Registry() *Registry {
	if b == nil {
		return nil
	}
	if b.registry != nil {
		return b.registry
	}
	return DefaultRegistry()
}

// Kicks returns the underlying guidance queue.
func (b *Bus) Kicks() *kick.KickEngine {
	if b == nil {
		return nil
	}
	return b.kicks
}

// Emit queues an inform for the surface its session reads on.
func (b *Bus) Emit(ctx context.Context, sessionID string, id ID, partial Envelope) {
	sessionID = strings.TrimSpace(sessionID)
	if b == nil || sessionID == "" {
		return
	}
	b.EmitMatch(ctx, sessionID, id, partial, MatchContext{Surface: b.surfaceFor(ctx, sessionID, id)})
}

// EmitMatch queues an inform with selector facts.
func (b *Bus) EmitMatch(ctx context.Context, sessionID string, id ID, partial Envelope, match MatchContext) {
	binding, opts := b.resolve(ctx, sessionID, id, partial, match)
	if binding == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if id == PhaseEntered || id == ProjectRootsChanged || id == ProjectPostureChanged {
		b.kicks.QueueDeferredLatest(sessionID, id.String(), binding.Render, opts...)
		return
	}
	b.kicks.QueueDeferred(sessionID, binding.Render, opts...)
}

// Render renders an inform for the turn opening being written, without queueing
// it. An inform no binding renders reads as its host marker, so its fact still
// reaches the turn.
func (b *Bus) Render(ctx context.Context, sessionID string, id ID, partial Envelope, live kick.CoordinatorKickRenderContext) (kick.RenderedKick, error) {
	binding, opts := b.resolve(ctx, sessionID, id, partial, MatchContext{Surface: b.surfaceFor(ctx, sessionID, id)})
	if binding == nil {
		return kick.HostMarker(id.String()), nil
	}
	return b.kicks.RenderNow(ctx, strings.TrimSpace(sessionID), binding.Render, live, opts...)
}

// resolve finds the binding an inform renders through; nil when none applies.
func (b *Bus) resolve(ctx context.Context, sessionID string, id ID, partial Envelope, match MatchContext) (*Binding, []kick.KickOption) {
	if b == nil || b.kicks == nil {
		return nil, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || id == "" {
		return nil, nil
	}
	if _, ok := ParseID(string(id)); !ok {
		return nil, nil
	}
	match.SessionID = sessionID
	reg := b.registryFor(ctx, sessionID)
	if reg == nil {
		return nil, nil
	}
	binding, err := reg.ResolveInform(id, match)
	if err != nil {
		// A run context without its workflow version is a host defect, not
		// something the model can repair.
		slog.ErrorContext(ctx, "anchor inform unresolved", "anchor", string(id), "session_id", sessionID, "error", err)
		return nil, nil
	}
	if binding == nil || binding.Render == "" {
		return nil, nil
	}
	gc := oar.NewGuardContext()
	gc.Session.Phase = match.Phase
	gc.Session.Surface = match.Surface
	gc.Session.PermissionProfile = match.Profile
	gc.Session.SessionPosture = match.SessionPosture
	if !reg.WhenMatches(binding, gc) {
		return nil, nil
	}
	return binding, append(partial.KickOptions(), bindingKickOptions(binding, reg)...)
}

func bindingKickOptions(binding *Binding, reg *Registry) []kick.KickOption {
	if strings.TrimSpace(binding.HintCode) != "" {
		return []kick.KickOption{kick.WithHintTarget(binding.HintCode, reg.RenderHint)}
	}
	opts := []kick.KickOption{kick.WithTemplateTarget(binding.Parts)}
	if binding.CurrentRoots {
		opts = append(opts, kick.WithCurrentRoots())
	}
	return opts
}

// HasLatest reports whether a latest-lifecycle inform is still queued or staged for sessionID.
func (b *Bus) HasLatest(sessionID string, id ID) bool {
	if b == nil || b.kicks == nil {
		return false
	}
	return b.kicks.HasLatest(sessionID, id.String())
}

// registryFor resolves session bindings before device bindings.
func (b *Bus) registryFor(ctx context.Context, sessionID string) *Registry {
	if r := RegistryFor(ctx, sessionID); r != nil {
		return r
	}
	return b.Registry()
}

// Render returns the text of an inform for a notice that is saved, not queued.
func (b *Bus) Render(ctx context.Context, sessionID string, id ID, vars map[string]any, reader prompts.Reader) (kick.RenderedKick, error) {
	if b == nil || b.kicks == nil {
		return kick.RenderedKick{}, fmt.Errorf("inform %s: guidance not configured", id)
	}
	reg := b.registryFor(ctx, sessionID)
	if reg == nil {
		return kick.RenderedKick{}, fmt.Errorf("inform %s: no registry", id)
	}
	binding, err := reg.ResolveInform(id, MatchContext{SessionID: sessionID, Surface: anchorcatalog.SurfaceFor(string(id))})
	if err != nil {
		return kick.RenderedKick{}, err
	}
	if binding == nil || strings.TrimSpace(binding.Render) == "" {
		return kick.RenderedKick{}, fmt.Errorf("inform %s has no text", id)
	}
	opts := append([]kick.KickOption{kick.WithVars(vars)}, bindingKickOptions(binding, reg)...)
	return b.kicks.RenderSaved(ctx, sessionID, binding.Render, reader, opts...)
}

// EmitEager stages worker data for first-prompt rendering.
func (b *Bus) EmitEager(ctx context.Context, sessionID string, id ID, data map[string]string) {
	if b == nil || b.kicks == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || id == "" {
		return
	}
	reg := b.registryFor(ctx, sessionID)
	if reg == nil {
		return
	}
	binding, err := reg.ResolveInform(id, MatchContext{SessionID: sessionID, Surface: b.surfaceFor(ctx, sessionID, id)})
	if err != nil || binding == nil || strings.TrimSpace(binding.Render) == "" {
		return
	}
	b.kicks.QueueEager(sessionID, binding.Render, data, bindingKickOptions(binding, reg)...)
}

// Drop removes a queued or staged inform.
func (b *Bus) Drop(sessionID string, id ID) {
	if b == nil || b.kicks == nil {
		return
	}
	render := ""
	if reg := b.Registry(); reg != nil {
		render = reg.InformRender(id)
	}
	if render == "" {
		render = string(id)
	}
	b.kicks.DropKickID(sessionID, render)
}

// FilterSuppressedHintCodes removes hints covered by the turn's guidance.
func FilterSuppressedHintCodes(codes []string, ctx api.CoordinatorRunContext, pendingTemplatesOrAnchors ...string) []string {
	if len(codes) == 0 {
		return codes
	}
	omit := map[string]struct{}{}
	for _, pending := range pendingTemplatesOrAnchors {
		id, ok := ParseID(strings.TrimSpace(pending))
		if !ok {
			continue
		}
		policy, ok := dedupPolicy(id)
		if !ok {
			continue
		}
		for _, code := range policy.OmitHintCodes {
			if id == ComposeDone && strings.TrimSpace(ctx.CoordinatorBrief) == "" {
				continue
			}
			omit[code] = struct{}{}
		}
	}
	if len(omit) == 0 {
		return codes
	}
	out := make([]string, 0, len(codes))
	for _, code := range codes {
		if _, skip := omit[code]; skip {
			continue
		}
		out = append(out, code)
	}
	return out
}

// OmitInformWhenBoardReinjected reads the board dedup rule.
func OmitInformWhenBoardReinjected(inform ID) bool {
	policy, ok := dedupPolicy(inform)
	if !ok {
		return false
	}
	for _, c := range policy.OmitInformWhen {
		if c == "board_reinjected" {
			return true
		}
	}
	return false
}
