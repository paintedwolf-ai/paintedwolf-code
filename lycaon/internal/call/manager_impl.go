package call

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// SQLManager implements CallManager against SQLite call_* tables.
type SQLManager struct {
	store *SQLStore
}

// NewSQLManager constructs a CallManager backed by call_* tables.
func NewSQLManager(database db.Handle) *SQLManager {
	return &SQLManager{store: NewSQLStore(database)}
}

// Reserve records path locks for an agent on a session plane. A file that
// another worker holds is blocked. An error reserves nothing.
func (m *SQLManager) Reserve(ctx context.Context, sessionID string, paths []string, agent string) (*ReservationResult, error) {
	sessionID, agent = strings.TrimSpace(sessionID), strings.TrimSpace(agent)
	files, err := m.bind(ctx, sessionID, agent, paths)
	if err != nil {
		return nil, err
	}
	var out *ReservationResult
	err = db.InTx(ctx, m.store.database, m.store.queries, nil, func(_ *db.Queries, tx *sql.Tx) (err error) {
		out, err = m.reserve(ctx, tx, sessionID, agent, files)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// reserve reserves bound files in the caller's transaction.
func (m *SQLManager) reserve(ctx context.Context, tx *sql.Tx, sessionID, agent string, files []reservedFile) (*ReservationResult, error) {
	store := m.store.within(tx)
	out := &ReservationResult{}
	for _, file := range files {
		holder, held, err := store.ReservationHolder(ctx, file.rootID, file.rel, agent)
		if err != nil {
			return nil, err
		}
		answer := FileReservation{RootID: file.rootID, Path: file.rel, Holder: holder}
		if holder != "" {
			if held != file.rel {
				answer.Nested = projectroot.DisplayOverlapping(file.display, file.rel, held)
			}
			out.Blocked = append(out.Blocked, file.display)
		} else {
			if answer.Added, err = store.InsertReservation(ctx, sessionID, agent, file.rootID, file.rel); err != nil {
				return nil, err
			}
			out.Reserved = append(out.Reserved, file.display)
		}
		out.Files = append(out.Files, answer)
	}
	return out, nil
}

// Release deletes one or more path reservations for an agent. An error releases
// nothing.
func (m *SQLManager) Release(ctx context.Context, sessionID string, paths []string, agent string) error {
	sessionID, agent = strings.TrimSpace(sessionID), strings.TrimSpace(agent)
	files, err := m.bind(ctx, sessionID, agent, paths)
	if err != nil {
		return err
	}
	return db.InTx(ctx, m.store.database, m.store.queries, nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := m.release(ctx, tx, sessionID, agent, files)
		return err
	})
}

// release releases bound files in the caller's transaction and returns how many
// the agent held.
func (m *SQLManager) release(ctx context.Context, tx *sql.Tx, sessionID, agent string, files []reservedFile) (int, error) {
	store := m.store.within(tx)
	released := 0
	for _, file := range files {
		held, err := store.DeleteReservation(ctx, sessionID, agent, file.rootID, file.rel)
		if err != nil {
			return 0, err
		}
		if held {
			released++
		}
	}
	return released, nil
}

// ReleaseAll clears every reservation held by an agent on a session.
func (m *SQLManager) ReleaseAll(ctx context.Context, sessionID string, agent string) error {
	sessionID = strings.TrimSpace(sessionID)
	agent = strings.TrimSpace(agent)
	if sessionID == "" || agent == "" {
		return nil
	}
	return m.store.DeleteAllReservationsForAgent(ctx, sessionID, agent)
}

// ListActiveReservations returns every path reservation on the session plane.
func (m *SQLManager) ListActiveReservations(ctx context.Context, sessionID string) ([]ActiveReservation, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	var out []ActiveReservation
	err := db.InReadSnapshot(ctx, m.store.database, func(tx *sql.Tx) error {
		store := m.store.within(tx)
		scope, err := store.folders(ctx, sessionID, "")
		if err != nil {
			return err
		}
		out, err = store.ListActiveReservations(ctx, sessionID, scope)
		return err
	})
	return out, err
}

func (m *SQLManager) folders(ctx context.Context, sessionID, agent string) (scope folderScope, err error) {
	err = db.InReadSnapshot(ctx, m.store.database, func(tx *sql.Tx) (err error) {
		scope, err = m.store.within(tx).folders(ctx, sessionID, agent)
		return err
	})
	return scope, err
}

// bind names the file that each path means to this agent.
func (m *SQLManager) bind(ctx context.Context, sessionID, agent string, paths []string) ([]reservedFile, error) {
	if sessionID == "" || agent == "" {
		return nil, ErrSessionNotFound
	}
	scope, err := m.folders(ctx, sessionID, agent)
	if err != nil {
		return nil, err
	}
	out := make([]reservedFile, len(paths))
	for i, raw := range paths {
		if out[i], err = scope.bind(raw); err != nil {
			return nil, err
		}
	}
	return out, nil
}
