// Package toolscope classifies tools by the project roots they need.
package toolscope

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// NoFolderAllowlist returns the tools callable with no folder attached, sorted.
func NoFolderAllowlist() ([]string, error) {
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return nil, err
	}
	return catalog.NoFolderAllowlist(), nil
}

// AllowedWithNoFolder reports whether name is on the catalog allowlist.
func AllowedWithNoFolder(name string) bool {
	names, err := NoFolderAllowlist()
	if err != nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(name))
	for _, candidate := range names {
		if strings.ToLower(candidate) == want {
			return true
		}
	}
	return false
}

// RequiresProjectRoots reports whether name needs an attached folder.
func RequiresProjectRoots(name string) bool {
	return !AllowedWithNoFolder(name)
}

// CallRequiresProjectRoots reports whether this call needs an attached folder:
// a tool off the allowlist always does, and an allowlisted tool does when the
// call carries an argument outside its catalog rootless argument set.
func CallRequiresProjectRoots(name string, args map[string]any) bool {
	if RequiresProjectRoots(name) {
		return true
	}
	allowed, scoped := toolcontract.RootlessCallArgs(name)
	if !scoped {
		return false
	}
	for arg := range args {
		if !slices.Contains(allowed, arg) {
			return true
		}
	}
	return false
}
