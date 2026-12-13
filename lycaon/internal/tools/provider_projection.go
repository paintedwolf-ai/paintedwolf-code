package tools

import (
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
