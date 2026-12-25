package scalefixture

import (
	_ "embed"
	"encoding/json"
	"regexp"
)

//go:embed layout.json
var layoutJSON []byte

type treeLayout struct {
	FilesPerDirectory   int      `json:"files_per_directory"`
	DirectoriesPerGroup int      `json:"directories_per_group"`
	Extensions          []string `json:"extensions"`
}

var layout = mustLoadLayout()

func mustLoadLayout() treeLayout {
	var l treeLayout
	if err := json.Unmarshal(layoutJSON, &l); err != nil {
		panic(err)
	}
	if l.FilesPerDirectory < 1 || l.DirectoriesPerGroup < 1 || len(l.Extensions) == 0 {
		panic("invalid scale fixture dimensions")
	}
	extension := regexp.MustCompile(`^[.][a-z0-9]+$`)
	seen := make(map[string]bool)
	for _, ext := range l.Extensions {
		if !extension.MatchString(ext) || seen[ext] {
			panic("invalid scale fixture extension: " + ext)
		}
		seen[ext] = true
	}
	return l
}

// TotalDirectories counts the root, group directories and leaf directories.
func (s Shape) TotalDirectories() int {
	groups := (s.Directories + layout.DirectoriesPerGroup - 1) / layout.DirectoriesPerGroup
	return 1 + groups + s.Directories
}
