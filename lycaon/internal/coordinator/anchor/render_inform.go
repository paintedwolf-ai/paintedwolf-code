package anchor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
)

// ErrNoInformBinding reports an inform no pack in the catalog renders.
var ErrNoInformBinding = errors.New("anchor: no inform Binding")

// ResolveInformRender returns the template stem for an inform binding.
func ResolveInformRender(ctx context.Context, id ID, match MatchContext) (string, error) {
	resolved, err := resolveInform(ctx, id, match)
	if err != nil {
		return "", err
	}
	return resolved.templateStem(id)
}

func resolveInform(ctx context.Context, id ID, match MatchContext) (ResolvedInform, error) {
	return resolveInformIn(RegistryFor(ctx, match.SessionID), id, match)
}

func resolveInformIn(reg *Registry, id ID, match MatchContext) (ResolvedInform, error) {
	if reg == nil {
		return ResolvedInform{}, fmt.Errorf("anchor: Binding registry not installed")
	}
	b, err := reg.ResolveInform(id, match)
	if err != nil {
		return ResolvedInform{}, err
	}
	if b == nil {
		return ResolvedInform{}, fmt.Errorf("%w for %s", ErrNoInformBinding, id)
	}
	return ResolvedInform{Binding: b, Registry: reg}, nil
}

// ResolvedInform pairs a matched inform binding with the registry that selected it.
type ResolvedInform struct {
	Binding  *Binding
	Registry *Registry
}

func (r ResolvedInform) templateStem(id ID) (string, error) {
	stem := strings.TrimSpace(r.Binding.Render)
	if stem == "" {
		return "", fmt.Errorf("anchor: empty render for Binding on %s", id)
	}
	return stem, nil
}

// RenderHint returns OAR hint copy when the resolved binding declares hint_code.
// When isHint is true, text is the registered message or bare code ([OAR-HINT-4]),
// and found reports whether a registered hint supplied non-empty message copy.
func (r ResolvedInform) RenderHint() (text string, isHint bool, found bool) {
	if r.Binding == nil || strings.TrimSpace(r.Binding.HintCode) == "" {
		return "", false, false
	}
	code := strings.TrimSpace(r.Binding.HintCode)
	if r.Registry == nil {
		return code, true, false
	}
	text, found = r.Registry.RenderHint(code)
	return text, true, found
}

// ResolveInformTarget resolves the matching inform binding for id when its
// condition holds.
func ResolveInformTarget(ctx context.Context, id ID, match MatchContext) (ResolvedInform, bool) {
	resolved, err := resolveInform(ctx, id, match)
	if err != nil {
		return ResolvedInform{}, false
	}
	gc := oar.NewGuardContext()
	gc.Session.Phase = match.Phase
	gc.Session.Surface = match.Surface
	gc.Session.PermissionProfile = match.Profile
	gc.Session.SessionPosture = match.SessionPosture
	if !resolved.Registry.WhenMatches(resolved.Binding, gc) {
		return ResolvedInform{}, false
	}
	return resolved, true
}

// InformRenderFor resolves a matching synchronous render stem.
func InformRenderFor(ctx context.Context, id ID, match MatchContext) string {
	resolved, ok := ResolveInformTarget(ctx, id, match)
	if !ok || resolved.Binding == nil {
		return ""
	}
	return strings.TrimSpace(resolved.Binding.Render)
}

// RenderInform resolves and renders a reader-free inform binding.
func RenderInform(
	ctx context.Context,
	id ID,
	match MatchContext,
	inj *prompts.InjectRenderer,
	vars map[string]any,
) (string, error) {
	return RegistryFor(ctx, match.SessionID).RenderInform(ctx, id, match, inj, vars)
}

// RenderInform renders a reader-free inform binding of this registry, which
// need not be the one in force.
func (r *Registry) RenderInform(ctx context.Context, id ID, match MatchContext, inj *prompts.InjectRenderer, vars map[string]any) (string, error) {
	resolved, err := resolveInformIn(r, id, match)
	if err != nil {
		return "", err
	}
	if text, hint, _ := resolved.RenderHint(); hint {
		return text, nil
	}
	if inj == nil {
		return "", fmt.Errorf("anchor: inject renderer not configured")
	}
	stem, err := resolved.templateStem(id)
	if err != nil {
		return "", err
	}
	return inj.Render(ctx, stem, vars)
}

// RenderInformWithReader resolves and renders an inform binding against a validated Reader.
func RenderInformWithReader(
	ctx context.Context,
	id ID,
	match MatchContext,
	inj *prompts.InjectRenderer,
	reader prompts.Reader,
	occurrence map[string]any,
) (string, error) {
	resolved, err := resolveInform(ctx, id, match)
	if err != nil {
		return "", err
	}
	if text, hint, _ := resolved.RenderHint(); hint {
		return text, nil
	}
	if inj == nil {
		return "", fmt.Errorf("anchor: inject renderer not configured")
	}
	stem, err := resolved.templateStem(id)
	if err != nil {
		return "", err
	}
	return inj.RenderWithReader(ctx, reader, stem, occurrence)
}

// SetInjectRenderer installs synchronous inject rendering.
func (b *Bus) SetInjectRenderer(r *prompts.InjectRenderer) {
	if b != nil {
		b.inject = r
	}
}

// RenderInform renders a reader-free inform through this bus.
func (b *Bus) RenderInform(ctx context.Context, id ID, match MatchContext, vars map[string]any) (string, error) {
	if b == nil {
		return "", fmt.Errorf("anchor: nil bus")
	}
	return RenderInform(ctx, id, match, b.inject, vars)
}

// RenderInformWithReader renders a reader-bound inform through this bus.
func (b *Bus) RenderInformWithReader(ctx context.Context, id ID, match MatchContext, reader prompts.Reader, occurrence map[string]any) (string, error) {
	if b == nil {
		return "", fmt.Errorf("anchor: nil bus")
	}
	return RenderInformWithReader(ctx, id, match, b.inject, reader, occurrence)
}
