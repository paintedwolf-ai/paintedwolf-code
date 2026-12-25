package app

import (
	"context"
	"errors"
	"io/fs"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

func checkWatchAuthority(b *serveBuilder, ctx context.Context, reg watch.Registration) (bool, watch.AuthorityReason, error) {
	owner := reg.Owner
	if b.storage.Database == nil {
		return false, watch.AuthorityReasonUnavailable, errors.New("watch database unavailable")
	}
	if owner.Kind == watch.OwnerPerson {
		ok, err := watch.PersonAccess(ctx, b.storage.Database, owner.ProjectID, owner.OwnerPersonID)
		if err != nil || !ok {
			return false, watch.AuthorityReasonOwnerAccessRevoked, err
		}
		return watch.ProjectRootAuthority(b.storage.Database)(ctx, reg)
	}
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return false, watch.AuthorityReasonSessionUnavailable, errors.New("session service unavailable")
	}
	sess, err := b.storage.Sessions.Sessions.Get(ctx, owner.SessionID)
	if errors.Is(err, sessionstore.ErrSessionNotFound) {
		return false, watch.AuthorityReasonSessionUnavailable, nil
	}
	if err != nil || sess == nil {
		return false, watch.AuthorityReasonSessionUnavailable, err
	}
	if owner.ProjectID == "" || sess.ProjectID != owner.ProjectID {
		return false, watch.AuthorityReasonProjectMismatch, nil
	}
	var task *api.WorkerTask
	if owner.Kind == watch.OwnerJob {
		if !sess.IsWorkerChild() || b.workerRuntime == nil || b.workerRuntime.Queue == nil {
			return false, watch.AuthorityReasonJobUnavailable, nil
		}
		var found bool
		task, found, err = b.workerRuntime.Queue.ReadTask(ctx, owner.WorkerJobID)
		if err != nil || !found || task == nil || task.Status.IsTerminal() || task.ProjectID != owner.ProjectID || task.ChildSessionID != sess.ID || task.ParentSessionID != sess.ParentSessionID {
			return false, watch.AuthorityReasonJobUnavailable, err
		}
	} else if sess.IsWorkerChild() {
		return false, watch.AuthorityReasonJobMismatch, nil
	}
	if reg.NeedsRootGrant() {
		current, err := currentWatchRoots(ctx, b, sess, task)
		if err != nil || !current.Covers(reg.Authority, reg.Conditions, nil) {
			return false, watch.AuthorityReasonSourceUnavailable, err
		}
	}
	return true, "", nil
}

func sourceUnchecked(ctx context.Context, reason watch.UncheckedReason, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &watch.SourceUncheckedError{Reason: reason, Cause: err}
}

func currentWatchRoots(ctx context.Context, b *serveBuilder, sess *api.Session, task *api.WorkerTask) (watch.Authority, error) {
	current, err := watch.ProjectAuthority(ctx, b.storage.Database, sess.ProjectID)
	if err != nil {
		return watch.Authority{}, err
	}
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Workspace == nil {
		return watch.Authority{}, errors.New("watch workspace unavailable")
	}
	scope := b.sessions.Manager.Workspace
	binding, bound, err := scope.Binding(ctx, sess)
	if err != nil {
		return watch.Authority{}, err
	}
	if bound {
		if b.storage.Projects == nil {
			return watch.Authority{}, errors.New("project registry unavailable")
		}
		base, err := b.storage.Projects.Get(ctx, sess.ProjectID)
		if err != nil {
			return watch.Authority{}, err
		}
		if err := git.NewManager().ValidateWorktree(ctx, binding.Toplevel, binding.WorktreePath, binding.Branch); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, git.ErrWorktreeMismatch) {
				return watch.Authority{}, nil
			}
			return watch.Authority{}, sourceUnchecked(ctx, watch.UncheckedReasonGit, err)
		}
		projected := project.WithWorktree(base, binding)
		for i, r := range current.Roots {
			for _, root := range projected.Roots {
				if root.ID == r.RootID {
					current.Roots[i].Path = root.Path
					branch := projected.BranchForRoot(root.ID)
					if branch == "" {
						branch = projected.SourceBranch
					}
					current.Roots[i].BranchID = string(branch)
					current.Roots[i].PrivateBranch = projected.SourceBranch != "" || branch != ""
				}
			}
		}
	}
	if task != nil {
		if task.WorkspaceRoot != "" {
			private, err := current.WorkerBranch(task.WorkspaceRoot)
			if errors.Is(err, fs.ErrNotExist) {
				return watch.Authority{}, nil
			}
			if err != nil {
				return watch.Authority{}, sourceUnchecked(ctx, watch.UncheckedReasonWorkerLayout, err)
			}
			return private, nil
		}
		if task.EffectiveScope().IsWrite() {
			return watch.Authority{}, nil
		}
	}
	return current, nil
}
