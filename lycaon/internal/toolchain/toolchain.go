// Package toolchain reads the toolchain catalog. catalog.yaml defines each
// toolchain's cache and opt-out environment, its home variable, the residual
// state no variable moves, and its version probe; catalog.generated.go is
// compiled from it, and every reader goes through this package.
package toolchain

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
)

// ID is a package-execution manager id or the executable the probe runs.
type ID string

// Variable is one environment entry the catalog declares.
type Variable struct {
	Name  string
	Value string
}

// Base is an OS-convention directory a residual path is relative to.
type Base string

const BaseUserConfig Base = "user_config"

var baseDirs = map[Base]func() (string, error){
	BaseUserConfig: os.UserConfigDir,
}

// Declared reports whether the base has an OS-convention resolver.
func (b Base) Declared() bool {
	_, ok := baseDirs[b]
	return ok
}

// Residual is per-run state no variable relocates or turns off.
type Residual struct {
	Base   Base
	Path   string
	Reason string
}

// Root resolves the residual path on this machine; false when the base has no
// directory here.
func (r Residual) Root() (string, bool) {
	resolve, ok := baseDirs[r.Base]
	if !ok {
		return "", false
	}
	dir, err := resolve()
	if err != nil || !filepath.IsAbs(dir) {
		return "", false
	}
	return filepath.Join(dir, r.Path), true
}

// Probe is the ordinary invocation that reports a toolchain's version.
type Probe struct {
	Executable string
	Args       []string
	Pattern    string
}

var compiledPatterns sync.Map

// Version extracts the reported version as "<executable> <version>", or ""
// when the output carries none.
func (p Probe) Version(output string) string {
	re, ok := compiledPatterns.Load(p.Pattern)
	if !ok {
		compiled, err := regexp.Compile(p.Pattern)
		if err != nil {
			return ""
		}
		re, _ = compiledPatterns.LoadOrStore(p.Pattern, compiled)
	}
	match := re.(*regexp.Regexp).FindStringSubmatch(output)
	if len(match) < 2 || match[1] == "" {
		return ""
	}
	return p.Executable + " " + match[1]
}

// Toolchain is one catalog entry.
type Toolchain struct {
	ID        ID
	Languages []string
	// CacheEnvironment values are directories below the OS cache convention.
	CacheEnvironment  []Variable
	OptOutEnvironment []Variable
	HomeEnvironment   string
	StartupWritesHome bool
	Residual          []Residual
	VersionProbe      Probe
}

// All returns the catalog in report-priority order.
func All() []Toolchain {
	return slices.Clone(catalog)
}

// Get returns the entry for a generated ID constant.
func Get(id ID) Toolchain {
	for _, tc := range catalog {
		if tc.ID == id {
			return tc
		}
	}
	return Toolchain{}
}

// Environment is what every agent command gets: each cache variable pointed
// below cacheDir, and each opt-out. A cache variable configured reports keeps
// that value instead. Without a cache directory the other cache variables are
// left to the toolchains' own defaults.
func Environment(cacheDir string, configured func(name string) (string, bool)) []string {
	var out []string
	for _, tc := range catalog {
		for _, v := range tc.CacheEnvironment {
			if configured != nil {
				if value, ok := configured(v.Name); ok {
					out = append(out, v.Name+"="+value)
					continue
				}
			}
			if filepath.IsAbs(cacheDir) {
				out = append(out, v.Name+"="+filepath.Join(cacheDir, v.Value))
			}
		}
		for _, v := range tc.OptOutEnvironment {
			out = append(out, v.Name+"="+v.Value)
		}
	}
	slices.Sort(out)
	return out
}

// ResidualRoots resolves every residual path on this machine.
func ResidualRoots() []string {
	var roots []string
	for _, tc := range catalog {
		for _, r := range tc.Residual {
			if root, ok := r.Root(); ok {
				roots = append(roots, root)
			}
		}
	}
	return roots
}
