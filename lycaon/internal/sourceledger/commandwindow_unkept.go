package sourceledger

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxUnkeptPaths bounds the files a result names; the rest are counted.
const maxUnkeptPaths = 20

// UnkeptContent names, by host path, the files a command changed whose earlier
// content history does not hold, so the change cannot be undone.
type UnkeptContent struct {
	Paths   []string
	Omitted int
}

// LateObservation is what a window's settlement found after its command's result
// was published with the comparison still open.
type LateObservation struct {
	SessionID, ToolCallID, CommandLine string
	// Uncompared are the folders with an incomplete comparison.
	Uncompared []string
	Unkept     UnkeptContent
	// UnkeptUnread means that Unkept could not be read.
	UnkeptUnread bool
}

// SetLateObservation installs the receiver of late findings. A settlement that
// found nothing to say reports nothing.
func (s *Commands) SetLateObservation(fn func(context.Context, LateObservation)) {
	s.windowsMu.Lock()
	defer s.windowsMu.Unlock()
	s.lateObservation = fn
}

// windowFolders names what a window recorded by host path.
type windowFolders struct {
	attached map[string]string
	outside  string
}

func newWindowFolders(outsideID string, roots []projectroot.RootRef) windowFolders {
	out := windowFolders{attached: make(map[string]string, len(roots)), outside: outsideID}
	for _, root := range roots {
		out.attached[root.ID] = root.Path
	}
	return out
}

// path is empty for a root that is no longer attached.
func (f windowFolders) path(rootID, rel string) string {
	if folder, ok := f.attached[rootID]; ok {
		return filepath.Join(folder, filepath.FromSlash(rel))
	}
	if rootID == f.outside {
		return projectroot.OutsideAbs(rel)
	}
	return ""
}

func (s *Commands) readUnkeptContent(ctx context.Context, windowID string, folders windowFolders) (UnkeptContent, error) {
	rows, err := s.queries.ListSourceCommandWindowUnkeptContent(ctx, sql.NullString{String: windowID, Valid: true})
	if err != nil {
		return UnkeptContent{}, err
	}
	var out UnkeptContent
	for _, row := range rows {
		path := folders.path(row.RootID, row.Path)
		if path == "" || len(out.Paths) == maxUnkeptPaths {
			out.Omitted++
			continue
		}
		out.Paths = append(out.Paths, path)
	}
	return out, nil
}

// settleUnkeptContent decides what the window's receipt says about lost content.
func (s *Commands) settleUnkeptContent(ctx context.Context, w *openCommandWindow) {
	unkept, err := s.readUnkeptContent(ctx, w.id, newWindowFolders(w.outside.rootID, rootRefsOf(w.roots)))
	if err != nil {
		slog.WarnContext(ctx, "command window unkept content", "window_id", w.id, "err", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unkept, w.unkeptUnread = unkept, err != nil
}

// reportLate tells the receiver what the published result could not say yet.
func (s *Commands) reportLate(ctx context.Context, o *OpenCommandWindow) {
	w := o.window
	w.receiptMu.Lock()
	due := w.receiptRequested
	w.receiptMu.Unlock()
	s.windowsMu.Lock()
	report := s.lateObservation
	s.windowsMu.Unlock()
	if !due || report == nil {
		return
	}
	late := LateObservation{SessionID: w.sessionID, ToolCallID: w.toolCallID, CommandLine: w.commandLine, Unkept: o.UnkeptContent(), UnkeptUnread: !w.unkeptKnown()}
	late.addUncompared(o.Coverage())
	if late.hasFinding() {
		report(context.WithoutCancel(ctx), late)
	}
}

func (l *LateObservation) addUncompared(coverage []FolderCoverage) {
	for _, folder := range coverage {
		if folder.State != api.SourceWindowCoverageComplete && folder.Folder != "" {
			l.Uncompared = append(l.Uncompared, folder.Folder)
		}
	}
}

func (l *LateObservation) hasFinding() bool {
	return len(l.Uncompared) > 0 || len(l.Unkept.Paths) > 0 || l.UnkeptUnread
}

func (w *openCommandWindow) unkeptKnown() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.unkeptUnread
}

// UnkeptContent states what settlement found; empty before it.
func (o *OpenCommandWindow) UnkeptContent() UnkeptContent {
	if o == nil || o.window == nil {
		return UnkeptContent{}
	}
	o.window.mu.Lock()
	defer o.window.mu.Unlock()
	return o.window.unkept
}
