package conditions

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// BlueprintMaterializedText requires authored content and a host-set lifecycle.
func BlueprintMaterializedText(content string) bool {
	meta, body := blueprintfile.SplitMarkdownFrontmatter(content)
	if strings.TrimSpace(body) == "" {
		return false
	}
	raw, ok := meta["status"]
	if !ok {
		return true
	}
	// Only a draft is still authored text; every later or undeclared lifecycle is not.
	return api.BlueprintStatus(fmt.Sprint(raw)) == api.BlueprintStatusDraft
}

// OptionsSelectionValidText validates the durable decision record Options asks
// the human to approve.
func OptionsSelectionValidText(content string) bool {
	return blueprintValidText("options_selection_valid", content)
}

func optionsSelectionRequirements() []blueprintRequirement {
	keys := []string{"criterion", "winner"}
	out := make([]blueprintRequirement, 0, len(keys))
	for _, key := range keys {
		out = append(out, blueprintRequirement{name: key, label: key, met: func(text string) bool {
			meta, _ := blueprintfile.SplitMarkdownFrontmatter(text)
			raw, ok := meta[key]
			return ok && strings.TrimSpace(fmt.Sprint(raw)) != ""
		}})
	}
	return out
}

// RegisterBlueprintDomain registers content predicates shared by Blueprint-backed workflows.
func RegisterBlueprintDomain(reg *ConditionRegistry, deps RegistryDeps) error {
	if reg == nil {
		return nil
	}
	entries := []struct {
		name string
		fn   func(string) bool
	}{
		{name: "blueprint_materialized", fn: BlueprintMaterializedText},
		{name: "options_selection_valid", fn: OptionsSelectionValidText},
	}
	for _, entry := range entries {
		if reg.Has(entry.name) {
			continue
		}
		check := entry
		if err := reg.Register(check.name, func(ctx EvalContext) (bool, error) {
			content, ok, err := planContent(ctx, deps)
			return ok && check.fn(content), err
		}); err != nil {
			return err
		}
	}
	return nil
}
