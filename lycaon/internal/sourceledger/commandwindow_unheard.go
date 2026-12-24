package sourceledger

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// ReportUnheard reports what windows of an earlier process found after their
// command's result was published, unless the chat holds the report already.
// signal is the host signal a delivered report is stored under, and roots are
// the folders a session works in.
func (s *Commands) ReportUnheard(
	ctx context.Context,
	signal func(toolCallID string) string,
	roots func(ctx context.Context, sessionID string) ([]projectroot.RootRef, error),
) error {
	s.windowsMu.Lock()
	report := s.lateObservation
	s.windowsMu.Unlock()
	if report == nil {
		return nil
	}
	windows, err := s.queries.ListUnheardSourceCommandWindows(ctx)
	if err != nil {
		return fmt.Errorf("list unheard command windows: %w", err)
	}
	for _, window := range windows {
		heard, err := s.queries.SessionHasHostSignal(ctx, db.SessionHasHostSignalParams{
			SessionID: window.SessionID, HostSignalID: signal(window.ToolCallID),
		})
		if err != nil {
			return fmt.Errorf("read delivered command observation: %w", err)
		}
		if heard != 0 {
			continue
		}
		late := LateObservation{SessionID: window.SessionID, ToolCallID: window.ToolCallID, CommandLine: window.CommandLine}
		if err := s.recordedFindings(ctx, window.ID, window.ProjectID, &late, roots); err != nil {
			slog.WarnContext(ctx, "read recorded command observation", "window_id", window.ID, "err", err)
			late.UnkeptUnread = true
		}
		if late.hasFinding() {
			report(ctx, late)
		}
	}
	return nil
}

func (s *Commands) recordedFindings(
	ctx context.Context, windowID, projectID string, late *LateObservation,
	roots func(ctx context.Context, sessionID string) ([]projectroot.RootRef, error),
) error {
	attached, err := roots(ctx, late.SessionID)
	if err != nil {
		return err
	}
	outsideID, err := s.outsideNamespace(ctx, projectID)
	if err != nil {
		return err
	}
	folders := newWindowFolders(outsideID, attached)
	ids, err := json.Marshal([]string{windowID})
	if err != nil {
		return err
	}
	coverage, err := s.windowCoverage(ctx, string(ids))
	if err != nil {
		return err
	}
	for i := range coverage[windowID] {
		folder := &coverage[windowID][i]
		folder.Folder = folders.path(folder.RootID, folder.Path)
	}
	late.addUncompared(coverage[windowID])
	late.Unkept, err = s.readUnkeptContent(ctx, windowID, folders)
	return err
}
