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

func (s *Commands) readUnkeptContent(ctx context.Context, w *openCommandWindow) (UnkeptContent, error) {
	rows, err := s.queries.ListSourceCommandWindowUnkeptContent(ctx, sql.NullString{String: w.id, Valid: true})
	if err != nil {
		return UnkeptContent{}, err
	}
	folders := make(map[string]string, len(w.roots))
	for _, root := range w.roots {
		folders[root.ID] = root.Path
	}
	var out UnkeptContent
	for _, row := range rows {
		if len(out.Paths) == maxUnkeptPaths {
			out.Omitted++
			continue
		}
		path := projectroot.OutsideAbs(row.Path)
		if folder, attached := folders[row.RootID]; attached {
			path = filepath.Join(folder, filepath.FromSlash(row.Path))
		}
		out.Paths = append(out.Paths, path)
	}
	return out, nil
}

// settleUnkeptContent decides what the window's receipt says about lost content.
func (s *Commands) settleUnkeptContent(ctx context.Context, w *openCommandWindow) {
	unkept, err := s.readUnkeptContent(ctx, w)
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
	late := LateObservation{SessionID: w.sessionID, ToolCallID: w.toolCallID, CommandLine: w.commandLine, Unkept: o.UnkeptContent()}
	for _, folder := range o.Coverage() {
		if folder.State != api.SourceWindowCoverageComplete {
			late.Uncompared = append(late.Uncompared, folder.Folder)
		}
	}
	late.UnkeptUnread = !w.unkeptKnown()
	if len(late.Uncompared) > 0 || len(late.Unkept.Paths) > 0 || late.UnkeptUnread {
		report(context.WithoutCancel(ctx), late)
	}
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
