package wiring

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
)

func SortedToolNamesFromMeta(metas []tools.ToolMeta) []string {
	names := make([]string, 0, len(metas))
	for _, meta := range metas {
		if strings.TrimSpace(meta.Name) != "" {
			names = append(names, meta.Name)
		}
	}
	sort.Strings(names)
	return names
}

func LegToolsContains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
