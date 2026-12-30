package toolexecution

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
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

// commandAuthorityForFilter is what the offered command schema describes. It
// describes nothing when the authority cannot be had.
func (e *Metadata) commandAuthorityForFilter(ctx context.Context, filter platform.ToolFilter) sandbox.CommandAuthority {
	_, authority, err := e.FreezeCommandAuthority(ctx, filter)
	if err != nil {
		return sandbox.CommandAuthority{}
	}
	return authority
}
