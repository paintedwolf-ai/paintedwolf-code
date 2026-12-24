package toolexecution

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

var (
	commandEffectMutation     = mustCommandEffect(toolcontract.CommandMutation)
	commandEffectExternalExec = mustCommandEffect(toolcontract.CommandExternalExec)
	commandEffectNetwork      = mustCommandEffect(toolcontract.CommandNetworkEgress)
)

func mustCommandEffect(classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
	effects, err := toolcontract.NewCommandEffects(classes...)
	if err != nil {
		panic(err)
	}
	return effects
}

// ProjectCommandMeta returns a projected copy of meta with its description and
// argument schema narrowed to the admitted command effects, without mutating
// the input ToolMeta.
func ProjectCommandMeta(meta tools.ToolMeta, effects toolcontract.CommandEffects, externalHidden, canPipeRead bool) tools.ToolMeta {
	out := meta
	out.DescriptionEffects = maps.Clone(meta.DescriptionEffects)
	out.Tags = slices.Clone(meta.Tags)
	out.ArgsSchema = jsonvalue.CloneMap(meta.ArgsSchema)
	parts := []string{"base"}
	var chunks []string
	if base := strings.TrimSpace(meta.Description); base != "" {
		chunks = append(chunks, base)
	}
	appendFragment := func(key string) {
		parts = append(parts, key)
		if frag := strings.TrimSpace(meta.DescriptionEffects[key]); frag != "" {
			chunks = append(chunks, frag)
		}
	}
	if effects.Allows(commandEffectMutation) {
		appendFragment("mutation")
	}
	if effects.Allows(commandEffectExternalExec) {
		appendFragment("external_exec")
		if canPipeRead {
			appendFragment("external_exec_read")
		}
		if !externalHidden {
			appendFragment("external_exec_selector")
		}
	}
	if effects.Allows(commandEffectNetwork) {
		appendFragment("network_egress")
	}
	out.Description = strings.TrimSpace(strings.Join(chunks, " "))
	out.DescriptionParts = parts
	out.ArgsSchema = toolschema.NarrowToolSchema("command", out.ArgsSchema, toolschema.ProjectOptions{
		CommandReadOnly: !effects.Allows(commandEffectExternalExec),
	})
	return out
}

// ProfileScratchWriteAllowed reports whether filter's profile and captured
// coordinator surface admit scratch writes:
//   - FreezeCommandEffects must succeed (requiring a captured coordinator
//     surface and never falling back to broader effects on error),
//   - admitted effects must allow CommandMutation (restriction, never
//     sufficient alone), AND
//   - "write" must not be explicitly denied by profile or runtime policy.
//
// Fails closed on any lookup error or missing policy boundary.
func (e *Metadata) ProfileScratchWriteAllowed(ctx context.Context, filter platform.ToolFilter) bool {
	if e == nil || e.policy == nil || strings.TrimSpace(filter.ProfileID) == "" {
		return false
	}
	if e.listingProfile != nil {
		ctx = e.listingProfile(ctx, filter.ProfileID)
	}
	frozenCtx, allowed, err := e.FreezeCommandEffects(ctx, filter)
	if err != nil || !allowed.Allows(commandEffectMutation) {
		return false
	}
	checker, ok := e.policy.(interface {
		ExplicitToolDenied(context.Context, string, string) (bool, error)
	})
	if !ok {
		return false
	}
	denied, err := checker.ExplicitToolDenied(frozenCtx, filter.ProfileID, "write")
	return err == nil && !denied
}

func (e *Metadata) commandEffectsForFilter(ctx context.Context, filter platform.ToolFilter) toolcontract.CommandEffects {
	if e == nil || e.policy == nil {
		return 0
	}
	if _, allowed, err := e.FreezeCommandEffects(ctx, filter); err == nil {
		return allowed
	}
	source, ok := e.policy.(interface {
		CommandEffects(context.Context, string) (toolcontract.CommandEffects, error)
	})
	if !ok {
		return 0
	}
	profileEffects, err := source.CommandEffects(ctx, filter.ProfileID)
	if err != nil {
		return 0
	}
	allowed, err := surfacecatalog.RestrictCommandEffects(profileEffects, filter.SurfaceID)
	if err != nil {
		return 0
	}
	return allowed
}
