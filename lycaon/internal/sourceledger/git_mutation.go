package sourceledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/pkg/api"
)

// GitMutationContext records a managed repository effect as its actor's.
// Watchers share the observation lock, so they cannot consume the movement first.
func (s *Git) GitMutationContext(ctx context.Context, projectID string, roots []RootSpec, actor Contributor) context.Context {
	if s == nil || s.gitReader == nil {
		return ctx
	}
	return gitstate.WithMutationObserver(ctx, func(ctx context.Context, mutation gitstate.Mutation) (func(context.Context) error, error) {
		affected, paths, unsaved := mutationScope(roots, mutation)
		if len(affected) == 0 {
			return nil, fmt.Errorf("the Git mutation has no attached source root")
		}
		return s.beginGitMutation(ctx, projectID, affected, paths, unsaved, actor)
	})
}

// KeepsText reports whether history stores the text of a file in the repository
// at dir before a Git effect replaces or removes it.
func (s *Git) KeepsText(ctx context.Context, projectID string, roots []RootSpec, dir, path string, size int64) bool {
	if s == nil || s.gitReader == nil {
		return false
	}
	_, refs, _ := mutationScope(roots, gitstate.Mutation{Dir: dir, Paths: []string{path}})
	return slices.ContainsFunc(refs, func(ref PathRef) bool { return s.inventory.keepsText(ctx, projectID, ref, size) })
}

// mutationScope addresses a repository effect by the attached roots that see
// it: the repository itself, folders inside it, or the folder that contains it.
func mutationScope(roots []RootSpec, mutation gitstate.Mutation) (affected []RootSpec, paths, unsaved []PathRef) {
	dir := gitrepo.CanonicalDir(mutation.Dir)
	for _, root := range roots {
		attached := gitrepo.CanonicalDir(root.Path)
		inside, isInside := gitrepo.RelWithin(dir, attached)
		above, isAbove := gitrepo.RelWithin(attached, dir)
		if !isInside && !isAbove {
			continue
		}
		affected = append(affected, root)
		collect := func(from []string) (refs []PathRef) {
			for _, path := range from {
				// History stores paths as text, so it has none for other names.
				rel, seen := path, utf8.ValidString(path)
				switch {
				case inside == above: // the repository's own folder
				case isInside:
					var under bool
					rel, under = strings.CutPrefix(path, inside+"/")
					seen = seen && under
				default:
					rel = above + "/" + path
				}
				if seen {
					refs = append(refs, PathRef{RootID: root.ID, Path: rel})
				}
			}
			return refs
		}
		paths = append(paths, collect(mutation.Paths)...)
		unsaved = append(unsaved, collect(mutation.Unsaved)...)
	}
	return affected, paths, unsaved
}

func (s *Git) beginGitMutation(ctx context.Context, projectID string, roots []RootSpec, paths, unsaved []PathRef, actor Contributor) (_ func(context.Context) error, err error) {
	release, err := s.lockObservations(ctx, projectID, roots)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	// Existing drift belongs to its previous observer, never this invocation.
	prior, err := s.observeRoots(ctx, projectID, roots, outsideGitChange)
	if err != nil {
		return nil, err
	}
	if err := s.inventory.followPaths(ctx, projectID, roots, unsaved); err != nil {
		return nil, err
	}
	if _, err := s.inventory.observePaths(ctx, projectID, roots, paths, prior, nil); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		defer release()
		observation, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		moved, gitErr := s.observeRoots(observation, projectID, roots, gitAttribution{actor: actor})
		_, pathErr := s.inventory.observePaths(observation, projectID, roots, paths, moved, &actor)
		return errors.Join(gitErr, pathErr)
	}, nil
}

// observeRoots returns the terminal transition id per root whose repository moved.
func (s *Git) observeRoots(ctx context.Context, projectID string, roots []RootSpec, attribution gitAttribution) (map[string]string, error) {
	terminal := make(map[string]string)
	var failures []error
	for _, root := range roots {
		id, err := s.observeRootGitState(ctx, projectID, root, attribution)
		if err != nil {
			failures = append(failures, err)
		} else if id != "" {
			terminal[root.ID] = id
		}
	}
	if len(terminal) > 0 {
		failures = append(failures, sourcefeed.EmitGitSignal(ctx, projectID, rootRefsOf(roots)))
	}
	return terminal, errors.Join(failures...)
}

func gitObservationKey(projectID string, root RootSpec) string {
	return projectID + "\x00" + root.BranchID.String() + "\x00" + root.ID
}

// outsideGitChange is a movement nobody here made.
var outsideGitChange = gitAttribution{actor: Contributor{Origin: api.SourceChangeOriginExternal}}

type gitAttribution struct {
	actor           Contributor
	commandWindowID string
}

// Stable ordering prevents multi-root inventory from deadlocking a path observer.
func (s *Git) lockObservations(ctx context.Context, projectID string, roots []RootSpec) (func(), error) {
	keys := make([]string, 0, len(roots))
	for _, root := range roots {
		keys = append(keys, gitObservationKey(projectID, root))
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	releases := make([]func(), 0, len(keys))
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, key := range keys {
		unlock, err := s.gitObservations.Acquire(ctx, key)
		if err != nil {
			release()
			return nil, err
		}
		releases = append(releases, unlock)
	}
	return release, nil
}
