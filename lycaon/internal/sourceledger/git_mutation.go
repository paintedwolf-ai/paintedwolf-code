package sourceledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourcefeed"
)

// GitMutationContext binds managed repository effects to their invoking turn.
// Watchers share the observation lock, so they cannot consume the movement first.
func (s *Git) GitMutationContext(ctx context.Context, projectID string, roots []RootSpec, actor Contributor) context.Context {
	if s == nil || s.gitReader == nil {
		return ctx
	}
	ctx = gitstate.WithContentKeeper(ctx, func(ctx context.Context, dir, path string) (bool, error) {
		root, err := mutatedRoot(roots, dir)
		if err != nil {
			return false, err
		}
		withheld, err := s.withheld(ctx, projectID, root.ID, path)
		return err == nil && !withheld, err
	})
	return gitstate.WithMutationObserver(ctx, func(ctx context.Context, dir string, paths gitstate.MutationPaths) (func(context.Context) error, error) {
		root, err := mutatedRoot(roots, dir)
		if err != nil {
			return nil, err
		}
		return s.beginGitMutation(ctx, projectID, roots, root, paths, actor)
	})
}

func mutatedRoot(roots []RootSpec, dir string) (RootSpec, error) {
	for _, root := range roots {
		if gitrepo.CanonicalDir(dir) == gitrepo.CanonicalDir(root.Path) {
			return root, nil
		}
	}
	return RootSpec{}, fmt.Errorf("the Git mutation has no attached source root")
}

func (s *Git) beginGitMutation(ctx context.Context, projectID string, roots []RootSpec, root RootSpec, paths gitstate.MutationPaths, actor Contributor) (func(context.Context) error, error) {
	release, err := s.gitObservations.Acquire(ctx, gitObservationKey(projectID, root))
	if err != nil {
		return nil, err
	}
	// Existing drift belongs to its previous observer, never this invocation.
	prior, err := s.observeRootGitState(ctx, projectID, root, gitAttribution{})
	if err != nil {
		release()
		return nil, err
	}
	if prior != "" {
		if err := sourcefeed.EmitGitSignal(ctx, projectID, rootRefsOf(roots)); err != nil {
			release()
			return nil, err
		}
	}
	named := slices.Concat(paths.Known, paths.Exact)
	refs := make([]PathRef, 0, len(named))
	for _, path := range named {
		refs = append(refs, PathRef{RootID: root.ID, Path: path})
	}
	if _, err := s.inventory.observePaths(ctx, projectID, roots, refs, map[string]string{root.ID: prior}, nil); err != nil {
		release()
		return nil, err
	}
	exact, err := s.inventory.readExactPaths(ctx, projectID, root, paths.Exact)
	if err != nil {
		release()
		return nil, err
	}
	return func(ctx context.Context) error {
		defer release()
		observation, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		id, gitErr := s.observeRootGitState(observation, projectID, root, gitAttribution{actor: actor})
		_, pathErr := s.inventory.observePaths(observation, projectID, roots, refs, map[string]string{root.ID: id}, &actor)
		exactErr := s.inventory.recordExactPaths(observation, projectID, root, exact, observationCause{actor: &actor, batchID: newID(), gitTransitionID: id})
		var signalErr error
		if id != "" {
			signalErr = sourcefeed.EmitGitSignal(observation, projectID, rootRefsOf(roots))
		}
		return errors.Join(gitErr, pathErr, exactErr, signalErr)
	}, nil
}

func gitObservationKey(projectID string, root RootSpec) string {
	return projectID + "\x00" + root.BranchID.String() + "\x00" + root.ID
}

type gitAttribution struct {
	actor           Contributor
	commandWindowID string
	// started is when the command began that may have moved HEAD. It is zero for a
	// managed mutation, which looks right before it begins.
	started time.Time
}

// within drops the attribution if the log shows no movement since the command
// began: the position then moved before it.
func (a gitAttribution) within(reflog []gitstate.RefLogEntry) gitAttribution {
	if !a.started.IsZero() && len(gitstate.EntriesSince(a.started, reflog)) == 0 {
		return gitAttribution{}
	}
	return a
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
