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

const pythonSecretClause = "python_resolves_secrets"

// ProjectPythonDescription records the description parts granted for this request.
func ProjectPythonDescription(meta ToolMeta, resolvesSecrets bool) ToolMeta {
	meta.DescriptionParts = []string{"base"}
	if clause := strings.TrimSpace(meta.DescriptionEffects[pythonSecretClause]); resolvesSecrets && clause != "" {
		meta.Description += " " + clause
		meta.DescriptionParts = append(meta.DescriptionParts, pythonSecretClause)
	}
	return meta
}

// Only the declared clause can explain a change to the Python description.
func PythonDescriptionOption(raw, offered ToolMeta) (bool, bool) {
	granted := slices.Contains(offered.DescriptionParts, pythonSecretClause)
	want := ProjectPythonDescription(raw, granted)
	return granted, offered.Description == want.Description && slices.Equal(offered.DescriptionParts, want.DescriptionParts)
}
