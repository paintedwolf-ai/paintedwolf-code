package gitengine

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

type pinFile struct {
	GitVersion string                 `yaml:"git_version"`
	LFSVersion string                 `yaml:"lfs_version"`
	Platforms  map[string]platformPin `yaml:"platforms"`
}

type platformPin struct {
	GitVersion      string   `yaml:"git_version,omitempty"`
	LFSVersion      string   `yaml:"lfs_version,omitempty"`
	URL             string   `yaml:"url"`
	Build           string   `yaml:"build"`
	ReportedVersion string   `yaml:"reported_version"`
	SHA256          string   `yaml:"sha256"`
	Git             string   `yaml:"git"`
	LFS             string   `yaml:"lfs"`
	ExecPath        string   `yaml:"exec_path"`
	RuntimePath     []string `yaml:"runtime_path,omitempty"`
	HostCABundle    bool     `yaml:"host_ca_bundle,omitempty"`
}

// Layout is a pinned toolchain's staged layout, with paths relative to its
// root, and what it needs from the host. The pin declares it per platform.
type Layout struct {
	// Git is the git executable.
	Git string
	// LFS is the Git LFS executable.
	LFS string
	// ExecPath is the directory of Git's helper programs.
	ExecPath string
	// RuntimePath lists directories the toolchain's helpers need ahead of the
	// host's PATH.
	RuntimePath []string
	// HostCABundle is true when the toolchain ships no trust store and its TLS
	// library has no usable default, so it needs the host's CA bundle.
	HostCABundle bool
}

// Root is the toolchain root a git executable at bin implies.
func (l Layout) Root(bin string) string {
	root := filepath.Clean(bin)
	for range strings.Split(l.Git, "/") {
		root = filepath.Dir(root)
	}
	return root
}

// pinnedPlatform is one platform's resolved pin.
type pinnedPlatform struct {
	gitVersion, lfsVersion, reportedVersion string
	layout                                  Layout
}

func resolvePlatform(p pinFile, goos, goarch string) (pinnedPlatform, error) {
	platform, ok := p.Platforms[platformKey(goos, goarch)]
	if !ok {
		return pinnedPlatform{}, missingPlatformError(goos, goarch)
	}
	resolved := pinnedPlatform{
		gitVersion:      strings.TrimSpace(platform.GitVersion),
		lfsVersion:      strings.TrimSpace(platform.LFSVersion),
		reportedVersion: strings.TrimSpace(platform.ReportedVersion),
		layout: Layout{
			Git:          platform.Git,
			LFS:          platform.LFS,
			ExecPath:     platform.ExecPath,
			RuntimePath:  platform.RuntimePath,
			HostCABundle: platform.HostCABundle,
		},
	}
	if resolved.gitVersion == "" {
		resolved.gitVersion = strings.TrimSpace(p.GitVersion)
	}
	if resolved.gitVersion == "" {
		return pinnedPlatform{}, fmt.Errorf("gitengine: pin.yaml missing git_version")
	}
	if resolved.lfsVersion == "" {
		resolved.lfsVersion = strings.TrimSpace(p.LFSVersion)
	}
	if resolved.reportedVersion == "" {
		return pinnedPlatform{}, fmt.Errorf("gitengine: pin.yaml missing reported version for %s/%s", goos, goarch)
	}
	for _, rel := range append([]string{platform.Git, platform.LFS, platform.ExecPath}, platform.RuntimePath...) {
		if rel == "" || !filepath.IsLocal(filepath.FromSlash(rel)) {
			return pinnedPlatform{}, fmt.Errorf("gitengine: pin.yaml layout for %s/%s has invalid path %q", goos, goarch, rel)
		}
	}
	return resolved, nil
}

func loadPin() (pinFile, error) {
	data, err := config.Read(config.GitEnginePin)
	if err != nil {
		return pinFile{}, err
	}
	var p pinFile
	err = config.DecodeYAML(data, &p)
	return p, err
}

// declaredPlatforms resolves every platform the pin declares, keyed by Go
// target "goos-goarch". One invalid entry refuses the whole pin.
var declaredPlatforms = sync.OnceValues(func() (map[string]pinnedPlatform, error) {
	p, err := loadPin()
	if err != nil {
		return nil, err
	}
	out := make(map[string]pinnedPlatform, len(p.Platforms))
	for key := range p.Platforms {
		goos, goarch, _ := strings.Cut(key, "-")
		platform, err := resolvePlatform(p, goos, goarch)
		if err != nil {
			return nil, err
		}
		out[key] = platform
	}
	return out, nil
})

// DeclaredLayouts lists every pinned platform's layout, keyed by Go target
// "goos-goarch".
func DeclaredLayouts() (map[string]Layout, error) {
	platforms, err := declaredPlatforms()
	if err != nil {
		return nil, err
	}
	out := make(map[string]Layout, len(platforms))
	for key, platform := range platforms {
		out[key] = platform.layout
	}
	return out, nil
}

// PinnedLayout is the running platform's entry in DeclaredLayouts.
func PinnedLayout() (Layout, error) {
	layouts, err := DeclaredLayouts()
	if err != nil {
		return Layout{}, err
	}
	return runningEntry(layouts)
}

func loadPinnedReportedVersion() (string, error) {
	platforms, err := declaredPlatforms()
	if err != nil {
		return "", err
	}
	platform, err := runningEntry(platforms)
	return platform.reportedVersion, err
}

// runningEntry selects the running Go target's entry from a per-platform map.
func runningEntry[T any](entries map[string]T) (T, error) {
	entry, ok := entries[platformKey(runtime.GOOS, runtime.GOARCH)]
	if !ok {
		return entry, missingPlatformError(runtime.GOOS, runtime.GOARCH)
	}
	return entry, nil
}

func missingPlatformError(goos, goarch string) error {
	return fmt.Errorf("gitengine: pin.yaml missing platform entry for %s/%s", goos, goarch)
}

func platformKey(goos, goarch string) string {
	return goos + "-" + goarch
}
