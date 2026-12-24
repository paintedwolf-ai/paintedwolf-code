package sourceledger

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// ErrChangesUnsettled reports that a finished command's changes are not all
// recorded, so what history holds for its session is a floor.
var ErrChangesUnsettled = errors.New("a finished command's changes are not all recorded")

// AwaitClosingWindows waits for windows whose process has ended, never for a
// running one, until they settle or the budget passes.
func AwaitClosingWindows(ctx context.Context, windows []SessionWindow, budget time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, window := range windows {
		if !window.Closing {
			continue
		}
		select {
		case <-window.Settled:
		case <-ctx.Done():
			return
		}
	}
}

// awaitSettled waits for the session's finished commands to be recorded.
func (s *Commands) awaitSettled(ctx context.Context, projectID, sessionID string) error {
	AwaitClosingWindows(ctx, s.OpenSessionWindows(projectID, sessionID), WindowSettleBudget)
	for _, window := range s.OpenSessionWindows(projectID, sessionID) {
		if window.Closing || window.Incomplete {
			return ErrChangesUnsettled
		}
	}
	return nil
}

// JobChangeTools names the tools whose calls changed files for a job, waiting
// for its session's finished commands. The names it returns with
// ErrChangesUnsettled are a floor.
func (s *Store) JobChangeTools(ctx context.Context, projectID, sessionID, jobID string) ([]string, error) {
	unsettled := s.Commands.awaitSettled(ctx, projectID, sessionID)
	names, err := s.queries.ListJobChangeTools(ctx, db.ListJobChangeToolsParams{ProjectID: strings.TrimSpace(projectID), JobID: strings.TrimSpace(jobID)})
	if err != nil {
		return nil, err
	}
	return names, unsettled
}

// CallChangedFile is one place a tool call changed. A move changes two.
type CallChangedFile struct {
	ToolCallID, RootID, Path string
}

// CallChangedFiles lists the files the named calls of a session changed,
// waiting for its finished commands. The files it returns with
// ErrChangesUnsettled are a floor.
func (s *Store) CallChangedFiles(ctx context.Context, projectID, sessionID string, toolCallIDs []string) ([]CallChangedFile, error) {
	ids, err := jsonArray(toolCallIDs)
	if err != nil {
		return nil, err
	}
	unsettled := s.Commands.awaitSettled(ctx, projectID, sessionID)
	rows, err := s.queries.ListCallChangedFiles(ctx, db.ListCallChangedFilesParams{ToolCallIds: ids, ProjectID: projectID, SessionID: sessionID})
	if err != nil {
		return nil, err
	}
	out := make([]CallChangedFile, 0, len(rows))
	for _, row := range rows {
		out = append(out, CallChangedFile{ToolCallID: row.ToolCallID, RootID: row.RootID, Path: row.Path})
		if row.FromPath != "" {
			out = append(out, CallChangedFile{ToolCallID: row.ToolCallID, RootID: row.FromRootID, Path: row.FromPath})
		}
	}
	return out, unsettled
}
