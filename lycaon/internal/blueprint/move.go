package blueprint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
)

// Move is the note of a plan file on its way to another path. It is stored
// before the file moves, and goes in the transaction that changes the records.
// Until then every record names From.
type Move struct {
	ProjectID string
	From, To  string
	// PlanID is the id in the document, empty when it declares none.
	PlanID string
	// Entry identifies the file itself.
	Entry string
}

// MoveJournal keeps at most one open note per project.
type MoveJournal interface {
	NoteMove(ctx context.Context, move Move) error
	OpenMove(ctx context.Context, projectID string) (Move, bool, error)
	// MovingProjects lists the projects with an open note.
	MovingProjects(ctx context.Context) ([]string, error)
	// CommitMove changes every record from From to To and removes the note, all
	// or nothing. announce publishes the change.
	CommitMove(ctx context.Context, move Move) (announce func(context.Context), err error)
	DropMove(ctx context.Context, projectID string) error
}

// UnfinishedMoveError means that a move of a plan was tried just now and its
// note is still open. The next Settle tries again.
type UnfinishedMoveError struct {
	From, To string
	// Occupied: the plan is at To, its records name From, and another file at
	// From keeps it from moving back. Moving that file away ends the move.
	Occupied bool
	Cause    error
}

func (e *UnfinishedMoveError) Error() string {
	if e.Occupied {
		return fmt.Sprintf("the plan is at %s, and another file is at %s, where the project expects the plan: %v", e.To, e.From, e.Cause)
	}
	return fmt.Sprintf("move the plan from %s to %s: %v", e.From, e.To, e.Cause)
}

func (e *UnfinishedMoveError) Unwrap() error { return e.Cause }

// stops reports whether the open move is in the way of a use of these plans.
func (e *UnfinishedMoveError) stops(paths []string) bool {
	return len(paths) == 0 || slices.ContainsFunc(paths, func(path string) bool {
		path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(path)))
		return path == e.From || path == e.To
	})
}

// unmovedError means that the plan and its records still have the old path and
// that no note is left.
type unmovedError struct{ cause error }

func (e *unmovedError) Error() string { return e.cause.Error() }
func (e *unmovedError) Unwrap() error { return e.cause }

// Settle carries out the open move of a project's plan, if there is one. Every
// use of the project's plans starts with it. A move that can't be finished
// stops only a use of the plan that moves; paths names the plans of the use,
// and without paths it may be any of them.
func (m *Manager) Settle(ctx context.Context, projectID string, paths ...string) error {
	if m == nil || m.Moves == nil {
		return nil
	}
	release, err := m.moving.Acquire(ctx, projectID)
	if err != nil {
		return err
	}
	announce, err := m.settleHeld(ctx, projectID)
	release()
	announce(ctx)
	var unfinished *UnfinishedMoveError
	if errors.As(err, &unfinished) && !unfinished.stops(paths) {
		return nil
	}
	return err
}

// RecoverMoves carries out the moves that were open when the program stopped.
// A note that has to stay open is reported by the next use of its project's plans.
func (m *Manager) RecoverMoves(ctx context.Context) error {
	projects, err := m.Moves.MovingProjects(ctx)
	if err != nil {
		return err
	}
	for _, projectID := range projects {
		if err := m.Settle(ctx, projectID); err != nil {
			slog.WarnContext(ctx, "finish moving a plan", "project_id", projectID, "error", err)
		}
	}
	return nil
}

func (m *Manager) move(ctx context.Context, projectID, from, to string) error {
	if m.Moves == nil {
		_, entry, err := m.files.identify(ctx, projectID, from)
		if err != nil {
			return err
		}
		return m.files.move(ctx, projectID, from, to, entry)
	}
	release, err := m.moving.Acquire(ctx, projectID)
	if err != nil {
		return err
	}
	settled, err := m.settleHeld(ctx, projectID)
	announce := silent
	if err == nil {
		announce, err = m.moveHeld(ctx, projectID, from, to)
	}
	release()
	settled(ctx)
	announce(ctx)
	return err
}

func (m *Manager) moveHeld(ctx context.Context, projectID, from, to string) (func(context.Context), error) {
	planID, entry, err := m.files.identify(ctx, projectID, from)
	if err != nil {
		return silent, err
	}
	move := Move{ProjectID: projectID, From: from, To: to, PlanID: planID, Entry: entry}
	if err := m.Moves.NoteMove(ctx, move); err != nil {
		return silent, err
	}
	return m.carryOut(context.WithoutCancel(ctx), move)
}

func (m *Manager) settleHeld(ctx context.Context, projectID string) (func(context.Context), error) {
	move, open, err := m.Moves.OpenMove(ctx, projectID)
	if err != nil || !open {
		return silent, err
	}
	ctx = context.WithoutCancel(ctx)
	announce, err := m.carryOut(ctx, move)
	var unmoved *unmovedError
	if errors.As(err, &unmoved) {
		slog.WarnContext(ctx, "a plan keeps its path", "project_id", projectID, "path", move.From, "error", err)
		return announce, nil
	}
	return announce, err
}

func silent(context.Context) {}

// carryOut takes an open move from wherever it stopped to its end: the file and
// all records at To, or all of them at From. Repeating it changes nothing.
func (m *Manager) carryOut(ctx context.Context, move Move) (func(context.Context), error) {
	path, entry, err := m.files.locate(ctx, move)
	if err != nil {
		return silent, unfinished(move, err)
	}
	if path == move.From {
		cause := m.files.move(ctx, move.ProjectID, move.From, move.To, entry)
		// The file may have moved although the move reported an error.
		if path, entry, err = m.files.locate(ctx, move); err != nil {
			return silent, unfinished(move, errors.Join(cause, err))
		}
		if path == move.From {
			return silent, m.keepOldPath(ctx, move, cause)
		}
	}
	if path == "" {
		return silent, m.keepOldPath(ctx, move, ErrNotFound)
	}
	announce, cause := m.Moves.CommitMove(ctx, move)
	if cause == nil {
		return announce, nil
	}
	if err := m.files.move(ctx, move.ProjectID, move.To, move.From, entry); err != nil {
		if errors.Is(err, ErrPathTaken) {
			return silent, &UnfinishedMoveError{From: move.From, To: move.To, Occupied: true, Cause: cause}
		}
		return silent, unfinished(move, errors.Join(cause, err))
	}
	return silent, m.keepOldPath(ctx, move, cause)
}

func (m *Manager) keepOldPath(ctx context.Context, move Move, cause error) error {
	if err := m.Moves.DropMove(ctx, move.ProjectID); err != nil {
		return unfinished(move, errors.Join(cause, err))
	}
	return &unmovedError{cause: cause}
}

func unfinished(move Move, cause error) error {
	return &UnfinishedMoveError{From: move.From, To: move.To, Cause: cause}
}
