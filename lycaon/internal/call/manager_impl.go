package call

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// SQLManager implements CallManager against SQLite call_* tables.
type SQLManager struct {
	store *SQLStore
}

// NewSQLManager constructs a CallManager backed by call_* tables.
func NewSQLManager(database db.Handle) *SQLManager {
	return &SQLManager{store: NewSQLStore(database)}
}

func (m *SQLManager) folders(ctx context.Context, session, agent string) (scope folderScope, err error) {
	err = db.InReadSnapshot(ctx, m.store.database, func(tx *sql.Tx) error {
		var e error
		scope, e = m.store.within(tx).folders(ctx, session, agent)
		return e
	})
	return scope, err
}

// Reserve records path locks for an agent on a session plane. An error reserves
// nothing.
func (m *SQLManager) Reserve(ctx context.Context, sessionID string, paths []string, agent string) (*ReservationResult, error) {
	files, err := m.bind(ctx, sessionID, agent, paths)
	if err != nil {
		return nil, err
	}
	var out *ReservationResult
	err = db.InTx(ctx, m.store.database, m.store.queries, nil, func(_ *db.Queries, tx *sql.Tx) error {
		var err error
		out, err = m.reserve(ctx, tx, sessionID, agent, files)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// reserve reserves paths in the caller's transaction. A path that another
// worker holds is blocked.
func (m *SQLManager) reserve(ctx context.Context, tx *sql.Tx, sessionID, agent string, files []reservedFile) (*ReservationResult, error) {
	store := m.store.within(tx)
	out := &ReservationResult{}
	for _, file := range files {
		path := file.display
		holder, err := store.ReservationHolder(ctx, file.rootID, file.rel, agent)
		if err != nil {
			return nil, err
		}
		if holder != "" {
			out.Blocked = append(out.Blocked, path)
			if out.BlockedBy == nil {
				out.BlockedBy = make(map[string]string)
			}
			out.BlockedBy[path] = holder
			continue
		}
		added, err := store.InsertReservation(ctx, sessionID, agent, file.rootID, file.rel)
		if err != nil {
			return nil, err
		}
		if added {
			out.Added = append(out.Added, path)
		}
		out.Reserved = append(out.Reserved, path)
	}
	return out, nil
}

// Release deletes one or more path reservations for an agent. An error releases
// nothing.
func (m *SQLManager) Release(ctx context.Context, sessionID string, paths []string, agent string) error {
	files, err := m.bind(ctx, sessionID, agent, paths)
	if err != nil {
		return err
	}
	return db.InTx(ctx, m.store.database, m.store.queries, nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := m.release(ctx, tx, sessionID, agent, files)
		return err
	})
}

// release releases paths in the caller's transaction and returns those that
// the agent held.
func (m *SQLManager) release(ctx context.Context, tx *sql.Tx, sessionID, agent string, files []reservedFile) ([]string, error) {
	store := m.store.within(tx)
	var released []string
	for _, file := range files {
		path := file.display
		held, err := store.DeleteReservation(ctx, sessionID, agent, file.rootID, file.rel)
		if err != nil {
			return nil, err
		}
		if held {
			released = append(released, path)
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

func (m *SQLManager) bind(ctx context.Context, sessionID, agent string, paths []string) ([]reservedFile, error) {
	if strings.TrimSpace(agent) == "" || strings.TrimSpace(sessionID) == "" {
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
