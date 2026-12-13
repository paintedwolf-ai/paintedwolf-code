package app

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func checkWatchAuthority(b *serveBuilder, ctx context.Context, reg watch.Registration) (bool, string, error) {
	owner := reg.Owner
	if b.storage.Database == nil {
		return false, "AUTHORITY_UNAVAILABLE", errors.New("watch database unavailable")
	}
	if owner.Kind == watch.OwnerPerson {
		ok, err := watch.PersonAccess(ctx, b.storage.Database, owner.ProjectID, owner.OwnerPersonID)
		if err != nil || !ok {
			return false, "OWNER_ACCESS_REVOKED", err
		}
		current, err := watch.ProjectAuthority(ctx, b.storage.Database, owner.ProjectID)
		if err != nil || !current.Covers(reg.Authority, reg.Conditions, nil) {
			return false, "SOURCE_UNAVAILABLE", err
		}
		return true, "", nil
	}
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return false, "SESSION_UNAVAILABLE", errors.New("session service unavailable")
	}
	sess, err := b.storage.Sessions.Sessions.Get(ctx, owner.SessionID)
	if errors.Is(err, sessionstore.ErrSessionNotFound) {
		return false, "SESSION_UNAVAILABLE", nil
	}
	if err != nil || sess == nil {
		return false, "SESSION_UNAVAILABLE", err
	}
	if owner.ProjectID == "" || sess.ProjectID != owner.ProjectID {
		return false, "PROJECT_MISMATCH", nil
	}
	var task *api.WorkerTask
	if owner.Kind == watch.OwnerJob {
		if !sess.IsWorkerChild() || b.workerRuntime == nil || b.workerRuntime.Queue == nil {
			return false, "JOB_UNAVAILABLE", nil
		}
		var found bool
		task, found, err = b.workerRuntime.Queue.ReadTask(ctx, owner.WorkerJobID)
		if err != nil || !found || task == nil || task.Status.IsTerminal() || task.ProjectID != owner.ProjectID || task.ChildSessionID != sess.ID || task.ParentSessionID != sess.ParentSessionID {
			return false, "JOB_UNAVAILABLE", err
		}
	} else if sess.IsWorkerChild() {
		return false, "JOB_MISMATCH", nil
	}
	for _, cond := range reg.Conditions {
		if cond.Kind != "file_change" && cond.Kind != "git_ref" {
			continue
		}
		current, err := currentWatchRoots(ctx, b, sess, task)
		if err != nil || !current.Covers(reg.Authority, reg.Conditions, nil) {
			return false, "SOURCE_UNAVAILABLE", err
		}
		break
	}
	return true, "", nil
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
			return watch.Authority{}, ctx.Err()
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
	if task != nil && task.WorkspaceRoot != "" {
		layout, err := workspace.LoadBranchLayout(task.WorkspaceRoot)
		if err != nil {
			return watch.Authority{}, nil
		}
		var private watch.Authority
		for _, r := range current.Roots {
			for _, root := range layout.Roots {
				if root.ID == r.RootID && !root.Outside {
					r.Path = root.Path
					r.PrivateBranch = true
					private.Roots = append(private.Roots, r)
				}
			}
		}
		return private, nil
	}
	return current, nil
}
