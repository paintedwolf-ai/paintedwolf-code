package profiles

import (
	"context"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetPersonalPlaces supplies the person's own folders that are closed to the
// programs of an action.
func (m *Service) SetPersonalPlaces(closed func(context.Context, hitl.ActionScope) []string) {
	m.personalPlaces = closed
}

// ClosedPersonalPlaces names the person's own folders on this computer that the
// programs of a session cannot read without an approval. What the person
// answered in the chat is left out, so an answer does not change the prompt.
func (m *Service) ClosedPersonalPlaces(ctx context.Context, sess *api.Session) []string {
	if m == nil || sess == nil || m.personalPlaces == nil {
		return nil
	}
	scope := hitl.ActionScope{ProjectID: sess.ProjectID, ProjectDir: sess.WorkspacePath}
	if m.workspace != nil {
		if dir, err := m.workspace.ActivePath(ctx, sess); err == nil && dir != "" {
			scope.ProjectDir = dir
		}
		roots, err := m.workspace.Paths(ctx, sess)
		if err != nil {
			return nil
		}
		for _, root := range roots {
			scope.Folders = append(scope.Folders, pathrule.Folder{Project: root, Here: root})
		}
	}
	places := slices.DeleteFunc(m.personalPlaces(ctx, scope), func(place string) bool {
		_, err := os.Stat(place)
		return err != nil
	})
	home, err := os.UserHomeDir()
	if err != nil {
		return places
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	for i, place := range places {
		if rel, err := filepath.Rel(home, place); err == nil && filepath.IsLocal(rel) {
			places[i] = filepath.Join("~", rel)
		}
	}
	return places
}
