// Package toolscope classifies tools by the project roots they need.
package toolscope

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/sandbox"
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

var stockRecallOperations = sandbox.KnownRecallViewOperations()

// RecallViewRootAllowed applies the underlying operation's root requirement to
// stock view hints and recovery actions, just as dispatch does for record reads.
func RecallViewRootAllowed(view string, count int, known bool) bool {
	if known && count > 0 {
		return true
	}
	op := stockRecallOperations[view]
	return op != "" && !RequiresProjectRoots(op)
}
