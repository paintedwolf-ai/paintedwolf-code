package call

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// folderScope is what a relative path of one worker means: its folder and the
// other folders of the project.
type folderScope struct {
	active string
	roots  []projectroot.RootRef
}

// reservedFile is a file by folder and path, and the way its worker writes it.
type reservedFile struct{ rootID, rel, display string }

func (s *SQLStore) folders(ctx context.Context, session, agent string) (folderScope, error) {
	sess, err := s.queries.GetSession(ctx, session)
	if db.IsNoRows(err) {
		return folderScope{}, ErrSessionNotFound
	}
	if err != nil {
		return folderScope{}, err
	}
	rows, err := s.queries.ListProjectRoots(ctx, sess.ProjectID)
	scope := folderScope{active: sess.WorkspaceRootID.String}
	if err != nil {
		return scope, err
	}
	for _, row := range rows {
		if row.Kind == "outside" {
			continue
		}
		scope.roots = append(scope.roots, projectroot.RootRef{ID: row.ID, Path: row.Path, Label: row.Label, Variable: row.Variable, IsPrimary: row.IsPrimary != 0})
	}
	if agent != "" {
		job, err := s.queries.GetWorkerJob(ctx, agent)
		if err != nil && !db.IsNoRows(err) {
			return scope, err
		}
		if err == nil {
			if job.ProjectID != sess.ProjectID {
				return scope, ErrSessionNotFound
			}
			if job.WorkspaceRootID.Valid {
				scope.active = job.WorkspaceRootID.String
			}
		}
	}
	return scope, nil
}

func (s folderScope) display(id, rel string) (string, error) {
	for _, r := range s.roots {
		if r.ID == id {
			return projectroot.DisplayPath(s.roots, s.active, id, rel), nil
		}
	}
	return "", ErrPathEscape
}

// bind resolves before cleaning, so ./@name stays a literal file in the active folder.
func (s folderScope) bind(raw string) (reservedFile, error) {
	if filepath.IsAbs(raw) {
		return reservedFile{}, ErrPathEscape
	}
	active, err := projectroot.ActiveRoot(s.roots, s.active)
	if err != nil {
		return reservedFile{}, ErrPathEscape
	}
	root, rel := projectroot.BindWorkerPath(s.roots, active.ID, raw)
	if root == "" || rel == "" || rel == "." {
		return reservedFile{}, ErrPathEscape
	}
	return reservedFile{root, rel, projectroot.DisplayPath(s.roots, s.active, root, rel)}, nil
}
