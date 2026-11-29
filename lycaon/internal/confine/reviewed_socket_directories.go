package confine

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
)

// reviewedSocketDirectories selects directory grants that can carry named
// listeners without including a protected area.
func reviewedSocketDirectories(c Confinement) []string {
	if len(c.GrantedWriteRoots) == 0 {
		return nil
	}
	protected := resolveEach(slices.Concat(
		SecretReadDenyRoots(), keyMaterialTreeRoots(), CredentialStorePaths(),
		c.ReadRoots, c.ReadDenyPaths, c.View.DeniedPaths, c.HostServicePaths, []string{"/dev"},
	))
	plane := CurrentControlPlane()
	scratch := fspath.CanonicalPath(c.Workspaces.SessionScratch)
	sharedTemp := HostTemporaryLocations()
	var reserved *regexp.Regexp
	if pattern := socketref.ControlPlanePathPattern(); pattern != "" {
		reserved = regexp.MustCompile(pattern)
	}
	var out []string
	for _, root := range resolveEach(c.GrantedWriteRoots) {
		if root == scratch || !filepath.IsAbs(root) || filepath.Dir(root) == root || plane.Meets(root) || slices.Contains(out, root) {
			continue
		}
		if reserved != nil && reserved.MatchString(root) {
			continue
		}
		if containsSharedTempRoot(root, sharedTemp) || slices.ContainsFunc(protected, func(path string) bool {
			return PathAtOrUnder(path, root) || PathAtOrUnder(root, path)
		}) {
			continue
		}
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			out = append(out, root)
		}
	}
	return out
}

func containsSharedTempRoot(root string, locations []string) bool {
	return slices.ContainsFunc(locations, func(location string) bool { return PathAtOrUnder(location, root) })
}
