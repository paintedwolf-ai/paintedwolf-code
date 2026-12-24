package projectroot

import (
	"path/filepath"
	"testing"
)

func TestBindRecordedPathNamesOneRootOrNone(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "inner")
	roots := []RootRef{{ID: "r-outer", Label: "outer", Path: outer, IsPrimary: true}, {ID: "r-inner", Label: "inner", Path: inner}}
	twice := append([]RootRef{{ID: "r-copy", Label: "copy", Path: inner}}, roots...)
	for name, tc := range map[string]struct {
		roots     []RootRef
		raw       string
		root, rel string
		bare      bool
	}{
		"deepest root":      {roots, filepath.Join(inner, "a.go"), "r-inner", "a.go", false},
		"two equal roots":   {twice, filepath.Join(inner, "a.go"), "", "", false},
		"root itself":       {roots, inner, "", "", false},
		"outside":           {roots, filepath.Dir(outer), "", "", false},
		"label":             {roots, "@inner/d/a.go", "r-inner", "d/a.go", false},
		"unknown label":     {roots, "@other/a.go", "", "", false},
		"label escape":      {roots, "@inner/../a.go", "", "", false},
		"bare":              {roots, " d/../a:v2.go ", "", "a:v2.go", true},
		"bare escape":       {roots, "../a.go", "", "", false},
		"empty":             {roots, " ", "", "", false},
		"bare with no root": {nil, "a.go", "", "a.go", true},
	} {
		root, rel, bare := BindRecordedPath(tc.roots, tc.raw)
		if root != tc.root || rel != tc.rel || bare != tc.bare {
			t.Errorf("%s: %q binds to (%q, %q, %v), want (%q, %q, %v)", name, tc.raw, root, rel, bare, tc.root, tc.rel, tc.bare)
		}
	}
}
