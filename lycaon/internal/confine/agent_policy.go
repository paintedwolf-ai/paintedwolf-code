package confine

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

type agentPolicyRegistration struct{ roots func() []string }

var (
	agentPolicyMu     sync.RWMutex
	agentPolicySource *agentPolicyRegistration
)

// SetAgentPolicyRootsSource installs registered roots until its owner releases it.
func SetAgentPolicyRootsSource(fn func() []string) func() {
	registration := &agentPolicyRegistration{roots: fn}
	agentPolicyMu.Lock()
	agentPolicySource = registration
	agentPolicyMu.Unlock()
	return func() {
		agentPolicyMu.Lock()
		defer agentPolicyMu.Unlock()
		if agentPolicySource == registration {
			agentPolicySource = nil
		}
		registration.roots = nil
	}
}

// agentPolicyRoots returns the registered roots plus extra, canonical and unique.
func agentPolicyRoots(extra []string) []string {
	roots := append([]string(nil), extra...)
	agentPolicyMu.RLock()
	var read func() []string
	if agentPolicySource != nil {
		read = agentPolicySource.roots
	}
	agentPolicyMu.RUnlock()
	if read != nil {
		roots = append(roots, read()...)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		canonical := fspath.CanonicalPath(root)
		if canonical == "" || canonical == string(filepath.Separator) || seen[canonical] {
			continue
		}
		seen[canonical] = true
		out = append(out, canonical)
	}
	return out
}

// AgentPolicyPath reports the loader location path falls in when it is agent
// policy below a registered project root or one of roots.
func AgentPolicyPath(path string, roots ...string) (protectedpath.AgentPolicyLocation, bool) {
	return AgentPolicyClassifier(roots...)(path)
}

// policyPlace is a folder whose files the loaders find below name in a project.
type policyPlace struct{ folder, name string }

// policyPlaces lists each root, and where a link keeps its settings folder.
func policyPlaces(roots []string) []policyPlace {
	resolved := agentPolicyRoots(roots)
	places := make([]policyPlace, 0, len(resolved))
	for _, root := range resolved {
		places = append(places, policyPlace{folder: root})
		entry := settingsoverlay.Dir(root)
		if folder := fspath.CanonicalPath(entry); folder != "" && !fspath.PathEqual(folder, entry) {
			places = append(places, policyPlace{folder: folder, name: settingsoverlay.DirName()})
		}
	}
	return places
}

// AgentPolicyClassifier resolves the roots once for classifying many paths.
func AgentPolicyClassifier(roots ...string) func(path string) (protectedpath.AgentPolicyLocation, bool) {
	places := policyPlaces(roots)
	var mu sync.Mutex
	var lastDir, lastCanonicalDir string
	return func(path string) (protectedpath.AgentPolicyLocation, bool) {
		if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
			return protectedpath.AgentPolicyLocation{}, false
		}
		var p string
		cleaned := filepath.Clean(path)
		dir, base := filepath.Dir(cleaned), filepath.Base(cleaned)
		if base != "" && base != "." && base != string(filepath.Separator) {
			if _, err := os.Lstat(cleaned); os.IsNotExist(err) {
				mu.Lock()
				cachedDir := ""
				if dir == lastDir {
					cachedDir = lastCanonicalDir
				}
				mu.Unlock()
				if cachedDir == "" {
					if info, dirErr := os.Lstat(dir); dirErr == nil && info.IsDir() {
						cachedDir = fspath.CanonicalPath(dir)
						if cachedDir != "" {
							mu.Lock()
							lastDir, lastCanonicalDir = dir, cachedDir
							mu.Unlock()
						}
					}
				}
				if cachedDir != "" {
					p = filepath.ToSlash(filepath.Join(cachedDir, base))
				}
			}
		}
		if p == "" {
			p = fspath.CanonicalPath(cleaned)
		}
		for _, place := range places {
			if !fspath.PathAtOrUnder(p, place.folder) || len(p) <= len(place.folder) {
				continue
			}
			// The prefix matched, possibly with folded case; the tail is the relative path.
			rel := filepath.Join(place.name, strings.TrimPrefix(p[len(place.folder):], string(filepath.Separator)))
			for _, location := range protectedpath.AgentPolicyLocations() {
				if location.Contains(rel) {
					return location, true
				}
			}
		}
		return protectedpath.AgentPolicyLocation{}, false
	}
}

// agentPolicySpecs protects every loader location below each project root.
func agentPolicySpecs(roots []string) []HardDenyWriteSpec {
	resolved := agentPolicyRoots(roots)
	if len(resolved) == 0 {
		return nil
	}
	memo := make(map[string]string, len(resolved)*16)
	dirCanon := make(map[string]string, len(resolved)*4)
	absent := make(map[string]bool, len(resolved)*16)
	for _, root := range resolved {
		memo[root] = root
		if info, err := os.Lstat(root); err == nil && info.IsDir() {
			dirCanon[root] = root
		}
	}
	var out []HardDenyWriteSpec
	for _, location := range protectedpath.AgentPolicyLocations() {
		for _, root := range resolved {
			switch {
			case location.Name != "":
				out = append(out, HardDenyWriteSpec{Layer: FloorAgentPolicy, Subpath: root, Regex: location.NameRegex()})
			case location.File != "":
				out = append(out, HardDenyWriteSpec{Layer: FloorAgentPolicy, Literal: resolveUnderCanonicalRoot(root, location.Path(root), memo, dirCanon, absent)})
			default:
				out = append(out, HardDenyWriteSpec{Layer: FloorAgentPolicy, Subpath: resolveUnderCanonicalRoot(root, location.Path(root), memo, dirCanon, absent)})
			}
		}
	}
	return out
}

// policyLookups are the names the loaders pass on their way to project
// configuration, inside the roots a program may write.
type policyLookups struct {
	// folders lie above a location. What takes such a name brings its content along.
	folders []string
	// links are locations that were themselves links; the content they led to
	// is protected where it lies.
	links []string
}

func agentPolicyLookups(roots, writeRoots []string) policyLookups {
	var out policyLookups
	seen := map[string]bool{}
	links := map[string]string{}
	add := func(list *[]string, name string) {
		if !seen[name] {
			seen[name] = true
			*list = append(*list, name)
		}
	}
	for _, root := range agentPolicyRoots(roots) {
		_, err := os.Lstat(root)
		missing := os.IsNotExist(err)
		for _, location := range protectedpath.AgentPolicyLocations() {
			if location.Name != "" {
				continue
			}
			for _, step := range lookupSteps(location.Path(root), links) {
				switch {
				case !underAny(filepath.Dir(step.name), writeRoots):
				case step.last && step.link:
					add(&out.links, step.name)
				case step.last:
				case missing && fspath.PathAtOrUnder(root, step.name):
					// A project that is not there yet has still to be made.
				default:
					add(&out.folders, step.name)
				}
			}
		}
	}
	return out
}

type lookupStep struct {
	name string
	// last is set where nothing remains to be looked up below the name.
	last, link bool
}

// lookupSteps lists every directory entry the lookup of an absolute path
// passes, following links as the kernel does. links remembers each entry's
// target, empty for anything but a link.
func lookupSteps(path string, links map[string]string) []lookupStep {
	const separator = string(filepath.Separator)
	var steps []lookupStep
	rest := strings.Split(filepath.Clean(path), separator)
	at := separator
	for followed := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			at = filepath.Dir(at)
			continue
		}
		name := filepath.Join(at, part)
		target, known := links[name]
		if !known {
			target, _ = os.Readlink(name)
			links[name] = target
		}
		steps = append(steps, lookupStep{name: name, last: len(rest) == 0, link: target != ""})
		if target == "" {
			at = name
			continue
		}
		if followed++; followed > 40 {
			break
		}
		if filepath.IsAbs(target) {
			at = separator
		}
		rest = append(strings.Split(target, separator), rest...)
	}
	return steps
}

func resolveUnderCanonicalRoot(root, full string, memo, dirCanon map[string]string, absent map[string]bool) string {
	if c, ok := memo[full]; ok {
		return c
	}
	parent, base := filepath.Dir(full), filepath.Base(full)
	if parent == full {
		c := fspath.CanonicalPath(full)
		memo[full] = c
		return c
	}
	if parent != root {
		_ = resolveUnderCanonicalRoot(root, parent, memo, dirCanon, absent)
	}
	if absent[parent] {
		absent[full] = true
		c := filepath.ToSlash(filepath.Clean(full))
		memo[full] = c
		return c
	}
	parentCanon, ok := dirCanon[parent]
	if !ok || parentCanon == "" {
		c := fspath.CanonicalPath(full)
		memo[full] = c
		return c
	}
	candidate := filepath.Join(parentCanon, base)
	info, err := os.Lstat(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			absent[full] = true
			c := filepath.ToSlash(filepath.Clean(candidate))
			memo[full] = c
			return c
		}
		c := fspath.CanonicalPath(full)
		memo[full] = c
		return c
	}
	c := fspath.CanonicalPath(full)
	memo[full] = c
	if info.IsDir() && c != "" {
		dirCanon[full] = filepath.FromSlash(c)
	}
	return c
}
