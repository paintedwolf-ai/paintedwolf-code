package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// evidenceCitationRoots resolves project roots and the session's active root.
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
	out := evidence.CitationRoots{Roots: refs, ProjectDir: primaryRootPath(refs)}
	out.ActiveRootID = strings.TrimSpace(sess.WorkspaceRootID.String)
	if out.ActiveRootID == "" {
		if primary, err := projectroot.ActiveRoot(refs, ""); err == nil {
			out.ActiveRootID = primary.ID
		}
	}
	return out, nil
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
func sessionCitationRoots(ctx context.Context, q *db.Queries, sessionID, projectDir string) (evidence.CitationRoots, error) {
	roots, err := evidenceCitationRoots(ctx, q, sessionID)
	if err != nil {
		return evidence.CitationRoots{}, err
	}
	if len(roots.Roots) == 0 {
		roots.ProjectDir = projectDir
	}
	return roots, nil
}
