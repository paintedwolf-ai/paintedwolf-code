package prompts

import (
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func withoutResearchTools(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		family, ok := toolcontract.FamilyOf(name)
		return ok && family == toolcontract.FamilyWebResearch
	})
}
