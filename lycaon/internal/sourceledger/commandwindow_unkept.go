package sourceledger

import (
	"context"
	"database/sql"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxUnkeptPaths bounds the files a result names; the rest are counted.
const maxUnkeptPaths = 64

// UnkeptContent names the files a command changed whose earlier content
// history does not hold, so the change cannot be undone.
type UnkeptContent []db.ListSourceCommandWindowUnkeptContentRow

// UnkeptContent reads a window's changes from the recorded versions.
func (s *Commands) UnkeptContent(ctx context.Context, windowID string) (UnkeptContent, error) {
	return s.queries.ListSourceCommandWindowUnkeptContent(ctx, sql.NullString{String: windowID, Valid: true})
}

// ActivityFact states the files by host path, or nil when nothing was lost.
// folders maps attached root IDs to their paths.
func (u UnkeptContent) ActivityFact(folders map[string]string, outsideID string) *api.EarlierContentNotKept {
	out := api.EarlierContentNotKept{Paths: []string{}}
	for _, file := range u {
		path := ""
		if folder := folders[file.RootID]; folder != "" {
			path = filepath.Join(folder, filepath.FromSlash(file.Path))
		} else if file.RootID == outsideID {
			path = projectroot.OutsideAbs(file.Path)
		}
		if path == "" || len(out.Paths) == maxUnkeptPaths {
			out.Omitted++
			continue
		}
		out.Paths = append(out.Paths, path)
	}
	if len(out.Paths) == 0 && out.Omitted == 0 {
		return nil
	}
	return &out
}

// UnkeptContent states what settlement found; nil before it, or when nothing was lost.
func (o *OpenCommandWindow) UnkeptContent() *api.EarlierContentNotKept {
	if o == nil || o.window == nil {
		return nil
	}
	w := o.window
	w.mu.Lock()
	defer w.mu.Unlock()
	folders := make(map[string]string, len(w.roots))
	for _, root := range w.roots {
		folders[root.ID] = root.Path
	}
	return w.unkept.ActivityFact(folders, w.outside.rootID)
}
