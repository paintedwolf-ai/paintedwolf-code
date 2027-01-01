package tools

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// ProjectProviderToolMeta derives generation guidance without changing execution schemas.
func ProjectProviderToolMeta(meta ToolMeta) ToolMeta {
	out := meta
	out.Description = strings.TrimSpace(meta.Description)
	out.ArgsSchema = toolschema.ProjectArgsSchema(meta.ArgsSchema)
	if meta.Name == toolcontract.ToolUpdateProgress {
		props, _ := out.ArgsSchema["properties"].(map[string]any)
		if _, has := props["objective"]; has {
			// The full declaration shape is enforced at admission. Keep the common
			// progress tool small even when verification is not part of this turn.
			props["objective"] = map[string]any{"type": "object", "description": "{artifact:{kind,identity,version},predicate:{kind,selector,expected,minimum,maximum,action_selector,checker}} for one row."}
		}
	}
	return out
}

// ProjectPythonDescription adds the description clauses that authority grants
// and records them.
func ProjectPythonDescription(meta ToolMeta, authority toolcontract.PythonAuthority) ToolMeta {
	meta.DescriptionParts = []string{"base"}
	for _, part := range []struct {
		key     string
		granted bool
	}{{toolschema.MutationClause, !authority.ReadOnly}, {toolschema.PythonSecretClause, authority.ResolvesSecrets}} {
		if clause := strings.TrimSpace(meta.DescriptionEffects[part.key]); part.granted && clause != "" {
			meta.Description += " " + clause
			meta.DescriptionParts = append(meta.DescriptionParts, part.key)
		}
	}
	return meta
}

// PythonDescriptionProjected reports whether only the declared clauses explain
// the difference between the raw and the offered Python description.
func PythonDescriptionProjected(raw, offered ToolMeta) bool {
	want := ProjectPythonDescription(raw, toolcontract.PythonAuthority{
		ReadOnly:        !slices.Contains(offered.DescriptionParts, toolschema.MutationClause),
		ResolvesSecrets: slices.Contains(offered.DescriptionParts, toolschema.PythonSecretClause),
	})
	return offered.Description == want.Description && slices.Equal(offered.DescriptionParts, want.DescriptionParts)
}
