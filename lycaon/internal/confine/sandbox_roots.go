package confine

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/toolchain"
)

// RootSource is why a boundary opens a directory.
type RootSource string

const (
	RootAttached     RootSource = "attached_root"
	RootScratch      RootSource = "scratch"
	RootGrant        RootSource = "grant"
	RootPackageStore RootSource = "package_store"
	RootCache        RootSource = "cache"
)

// SandboxRoot is one access the boundary allows at a path it was opened for.
type SandboxRoot struct {
	Path   string
	Access FilesystemAccess
	Source RootSource
}

// SandboxRoots lists the paths req's boundary was opened for, each with the
// accesses that boundary's own rules allow there. A path they refuse to read
// is absent. ok is false when no boundary can be established.
func SandboxRoots(req Request) ([]SandboxRoot, bool) {
	c, ok := ConfinementFor(req, "inventory")
	if !ok {
		return nil, false
	}
	if c.HostExecution {
		return []SandboxRoot{{Path: "/", Access: AccessRead, Source: RootGrant}, {Path: "/", Access: AccessWrite, Source: RootGrant}}, true
	}
	rules, err := filesystemRules(*c)
	if err != nil {
		return nil, false
	}
	var out []SandboxRoot
	listed := map[string]bool{}
	for _, opened := range c.openedPaths() {
		for _, path := range opened.paths {
			if strings.TrimSpace(path) == "" {
				continue
			}
			path = fspath.CanonicalPath(path)
			if path == "" || listed[path] {
				continue
			}
			listed[path] = true
			if !rules.Verdict(AccessRead, path).Allowed {
				continue
			}
			out = append(out, SandboxRoot{Path: path, Access: AccessRead, Source: opened.source})
			if rules.Verdict(AccessWrite, path).Allowed {
				out = append(out, SandboxRoot{Path: path, Access: AccessWrite, Source: opened.source})
			}
		}
	}
	return out, true
}

type openedPaths struct {
	source RootSource
	paths  []string
}

// openedPaths groups the boundary's inputs by reason, the most specific first.
func (c Confinement) openedPaths() []openedPaths {
	protected := func(grants []ProtectedPathGrant) []string {
		var paths []string
		for _, g := range grants {
			paths = append(paths, g.ResolvedPath)
		}
		return paths
	}
	return []openedPaths{
		{RootAttached, c.Roots},
		{RootScratch, append(c.privateWorkRoots(), c.Workspaces.SessionOutput)},
		{RootGrant, slices.Concat(
			c.GrantedWriteRoots, c.GrantedPaths.WriteFiles, c.GrantedPaths.ReadRoots, c.GrantedPaths.ReadFiles,
			protected(c.ProtectedWriteGrants), protected(c.ProtectedReadGrants), environmentWriteRoots(),
		)},
		{RootPackageStore, toolchain.ResidualRoots()},
		{RootCache, osDefaultWriteRoots()},
	}
}
