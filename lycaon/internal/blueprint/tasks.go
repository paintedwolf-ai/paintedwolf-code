package blueprint

import (
	"strings"
)

// Task is a decomposable blueprint work unit with verification commands and touched files.
type Task struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Files     []string `json:"files"`
	DependsOn []string `json:"depends_on,omitempty"`
	Verify    []string `json:"verify"`
}

// CompletionCriteria builds leg criteria from a blueprint task.
func CompletionCriteria(task Task) []string {
	out := []string{"job:complete", "summary:present"}
	for _, f := range task.Files {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, "file:modified:"+f)
		}
	}
	for _, cmd := range task.Verify {
		cmd = strings.TrimSpace(cmd)
		if cmd != "" {
			out = append(out, "test:pass:"+cmd)
		}
	}
	return out
}
