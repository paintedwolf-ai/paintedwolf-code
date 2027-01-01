package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// evidenceCitationRoots resolves the project roots, in the chat's linked checkout
// if it has one, and the session's active root.
// Unrooted path tokens use the primary root directory.
func evidenceCitationRoots(ctx context.Context, q *db.Queries, sessionID string) (evidence.CitationRoots, error) {
	sess, err := q.GetSession(ctx, sessionID)
	if err != nil {
		return evidence.CitationRoots{}, fmt.Errorf("resolve evidence roots: %w", err)
	}
	if strings.TrimSpace(sess.ProjectID) == "" {
		return evidence.CitationRoots{}, nil
	}
	rows, err := q.ListProjectRoots(ctx, sess.ProjectID)
	if err != nil {
		return evidence.CitationRoots{}, fmt.Errorf("resolve evidence roots: %w", err)
	}
	refs := projectRootRefs(rows)
	worktree, err := q.GetSessionWorktree(ctx, sess.RootSessionID)
	switch {
	case err == nil:
		refs = project.SubstituteWorktreeRoots(refs, project.Binding{
			ID: worktree.WorktreeID, Toplevel: worktree.Toplevel, WorktreePath: worktree.WorktreePath,
			Branch: worktree.Branch, BaseBranch: worktree.BaseBranch,
		})
	case !db.IsNoRows(err):
		return evidence.CitationRoots{}, fmt.Errorf("resolve evidence roots: %w", err)
	}
	out := evidence.CitationRoots{Roots: refs, ProjectDir: primaryRootPath(refs)}
	out.ActiveRootID = strings.TrimSpace(sess.WorkspaceRootID.String)
	if out.ActiveRootID == "" {
		if primary, err := projectroot.ActiveRoot(refs, ""); err == nil {
			out.ActiveRootID = primary.ID
		}
	}
	return out, nil
}

// custodyRoots are the session's roots together with its own folders.
func custodyRoots(ctx context.Context, s *sqlCore, q *db.Queries, sessionID string) (evidence.CitationRoots, error) {
	roots, err := evidenceCitationRoots(ctx, q, sessionID)
	if err != nil || s.dataDir == "" {
		return roots, err
	}
	name, err := q.SessionScratchName(ctx, sessionID)
	if err != nil {
		return evidence.CitationRoots{}, fmt.Errorf("resolve the session's own folders: %w", err)
	}
	if name != "" {
		state := fspath.CanonicalPath(s.dataDir)
		roots.Areas = projectroot.SessionAreas{
			Scratch: enginepaths.SessionScratchUnder(state, name),
			Output:  enginepaths.SessionOutputUnder(state, name),
		}
	}
	return roots, nil
}

// projectRootRefs converts persisted project roots to path-resolution refs,
// primary first.
func projectRootRefs(rows []db.ProjectRoots) []projectroot.RootRef {
	refs := make([]projectroot.RootRef, 0, len(rows))
	for _, r := range rows {
		if r.IsPrimary != 0 {
			refs = append(refs, projectroot.RootRef{ID: r.ID, Label: r.Label, Variable: r.Variable, Path: r.Path, IsPrimary: true})
		}
	}
	for _, r := range rows {
		if r.IsPrimary == 0 {
			refs = append(refs, projectroot.RootRef{ID: r.ID, Label: r.Label, Variable: r.Variable, Path: r.Path})
		}
	}
	return refs
}

func primaryRootPath(refs []projectroot.RootRef) string {
	if primary, err := projectroot.ActiveRoot(refs, ""); err == nil {
		return primary.Path
	}
	return ""
}

// sessionCitationRoots resolves the session's roots, anchoring a session with
// no attached roots at the caller's project directory.
func sessionCitationRoots(ctx context.Context, s *sqlCore, q *db.Queries, sessionID, projectDir string) (evidence.CitationRoots, error) {
	roots, err := custodyRoots(ctx, s, q, sessionID)
	if err != nil {
		return evidence.CitationRoots{}, err
	}
	if len(roots.Roots) == 0 {
		roots.ProjectDir = projectDir
	}
	return roots, nil
}
