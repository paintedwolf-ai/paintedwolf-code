package git

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
)

type rootKey struct {
	projectID string
	path      string
}

// rootToplevel is one root's settled answer from git: the repository that
// contains it, or none.
type rootToplevel struct {
	canonical string
	top       string
	ok        bool
}

type probingRoot struct {
	canonical string
	count     int
}

// toplevelProbe asks git for the repository containing a path; settled is
// false when git could not answer, so the answer is not remembered.
type toplevelProbe func(ctx context.Context, rootPath string) (top string, ok, settled bool)

// discover groups roots by repository, asking git only for roots it has not
// settled. A root's answer lasts until the project's root set drops it or a
// structural change covers it.
func (c *RepoSetCache) discover(ctx context.Context, projectID string, roots []projectroot.RootRef, epoch uint64) []RepoRef {
	c.keepToplevels(projectID, roots)
	return groupRepos(roots, func(root projectroot.RootRef) (string, bool) {
		key := rootKey{projectID: projectID, path: filepath.Clean(root.Path)}
		canonical := gitrepo.CanonicalDir(root.Path)
		c.mu.Lock()
		known, found := c.toplevels[key]
		if !found {
			p := c.probing[key]
			p.canonical = canonical
			p.count++
			c.probing[key] = p
		}
		c.mu.Unlock()
		if found {
			return known.top, known.ok
		}
		top, ok, settled := c.probe(ctx, root.Path)
		c.mu.Lock()
		if p := c.probing[key]; p.count <= 1 {
			delete(c.probing, key)
		} else {
			p.count--
			c.probing[key] = p
		}
		if settled && c.invalidations[projectID] == epoch {
			c.toplevels[key] = rootToplevel{canonical: canonical, top: top, ok: ok}
		}
		c.mu.Unlock()
		return top, ok
	})
}

// keepToplevels forgets answers for roots the project's current set no longer holds.
func (c *RepoSetCache) keepToplevels(projectID string, roots []projectroot.RootRef) {
	current := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		current[filepath.Clean(root.Path)] = struct{}{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.toplevels {
		if key.projectID != projectID {
			continue
		}
		if _, kept := current[key.path]; !kept {
			delete(c.toplevels, key)
		}
	}
}

// RegisterRepochangeObserver forgets a root's repository when a structural
// change covers the root, such as a .git entry appearing or leaving, until
// the returned release runs.
func (c *RepoSetCache) RegisterRepochangeObserver() (release func()) {
	if c == nil {
		return func() {}
	}
	return repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		changed := structuralDirs(ev)
		if len(changed) == 0 {
			return
		}
		c.forgetCovered(changed)
	})
}

// structuralDirs names the directories whose repository membership an event
// may have changed. A change inside .git changes the event's own directory.
func structuralDirs(ev repochange.Event) []string {
	set := repochange.StructuralPaths(ev)
	dir := gitrepo.CanonicalDir(ev.ProjectDir)
	if dir == "" {
		return nil
	}
	if set.Full {
		return []string{dir}
	}
	dirs := make([]string, 0, len(set.Paths))
	for _, path := range set.Paths {
		if path == ".git" || strings.HasPrefix(path, ".git/") {
			dirs = append(dirs, dir)
			continue
		}
		dirs = append(dirs, filepath.Join(dir, filepath.FromSlash(path)))
	}
	return dirs
}

func (c *RepoSetCache) forgetCovered(changed []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	projects := make(map[string]struct{})
	for key, known := range c.toplevels {
		for _, dir := range changed {
			if known.canonical == dir || strings.HasPrefix(known.canonical, dir+string(filepath.Separator)) {
				delete(c.toplevels, key)
				projects[key.projectID] = struct{}{}
				break
			}
		}
	}
	for key, p := range c.probing {
		for _, dir := range changed {
			if p.canonical == dir || strings.HasPrefix(p.canonical, dir+string(filepath.Separator)) {
				projects[key.projectID] = struct{}{}
				break
			}
		}
	}
	for projectID := range projects {
		c.invalidations[projectID]++
	}
	for key := range c.entries {
		if _, affected := projects[key.projectID]; affected {
			delete(c.entries, key)
		}
	}
}
