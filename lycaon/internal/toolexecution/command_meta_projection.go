package toolexecution

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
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

// ProjectCommandMeta composes the command tool description and argument schema
// from the admitted command effects.
func ProjectCommandMeta(meta tools.ToolMeta, effects toolcontract.CommandEffects, externalHidden bool) tools.ToolMeta {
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
		if !externalHidden {
			appendFragment("external_exec_selector")
		}
	}
	if effects.Allows(commandEffectNetwork) {
		appendFragment("network_egress")
	}
	meta.Description = strings.TrimSpace(strings.Join(chunks, " "))
	meta.DescriptionParts = parts
	meta.ArgsSchema = toolschema.NarrowToolSchema("command", meta.ArgsSchema, toolschema.ProjectOptions{
		CommandReadOnly: !effects.Allows(commandEffectExternalExec),
	})
	return meta
}

// ProfileScratchWriteAllowed reports whether filter's profile and optional
// coordinator surface admit scratch writes:
//   - profile+surface command effects must resolve and allow CommandMutation
//     (restriction, never sufficient alone), AND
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
	var allowed toolcontract.CommandEffects
	if _, frozen, err := e.FreezeCommandEffects(ctx, filter); err == nil {
		allowed = frozen
	} else {
		source, ok := e.policy.(interface {
			CommandEffects(context.Context, string) (toolcontract.CommandEffects, error)
		})
		if !ok {
			return false
		}
		profileEffects, cErr := source.CommandEffects(ctx, filter.ProfileID)
		if cErr != nil {
			return false
		}
		restricted, rErr := surfacecatalog.RestrictCommandEffects(profileEffects, filter.SurfaceID)
		if rErr != nil {
			return false
		}
		allowed = restricted
	}
	if !allowed.Allows(commandEffectMutation) {
		return false
	}
	checker, ok := e.policy.(interface {
		ExplicitToolDenied(context.Context, string, string) (bool, error)
	})
	if !ok {
		return false
	}
	denied, err := checker.ExplicitToolDenied(ctx, filter.ProfileID, "write")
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
