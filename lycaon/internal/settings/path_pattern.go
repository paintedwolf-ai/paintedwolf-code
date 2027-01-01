package settings

import (
	"cmp"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/pathrule"
)

// patternCoversFile reports whether a pattern written in a project's rules
// covers target, a path in the folder root or an absolute one.
func patternCoversFile(root, pattern, target string) bool {
	if strings.TrimSpace(target) == "" {
		return false
	}
	root = cmp.Or(root, "/")
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	return pathrule.Covers(pattern, []pathrule.Folder{{Project: root, Here: root}}, target)
}
