package packboard

import "strings"

var rowNames = map[string]string{
	"Now":                     "now",
	"Worktree":                "worktree",
	"Other repos":             "other_repos",
	"Scan":                    "scan",
	"Latest scan attempt":     "scan",
	"Worker":                  "worker",
	"Work":                    "work",
	"Reserved paths (active)": "reserved_paths",
	"Overlay plan":            "overlay_plan",
	"Merge":                   "merge",
	"Flags":                   "flags",
}

// RowNames reports for each named kind of board row whether lines hold one.
func RowNames(lines []string) map[string]bool {
	shown := make(map[string]bool, len(rowNames))
	for _, name := range rowNames {
		shown[name] = false
	}
	for _, line := range lines {
		label, _, _ := strings.Cut(strings.TrimSpace(line), ":")
		if name, ok := rowNames[label]; ok {
			shown[name] = true
		}
	}
	return shown
}
