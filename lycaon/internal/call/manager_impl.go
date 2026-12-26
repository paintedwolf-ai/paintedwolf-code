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
func NewSQLManager(database db.Handle, sessions SessionLookup) *SQLManager {
	return &SQLManager{store: NewSQLStore(database, sessions)}
}

// Holder is the agent that a reservation is for, on the session and in the
// project that it holds paths of.
type Holder struct {
	SessionID  string
	ProjectDir string
	Agent      string
}

// Holder resolves the project of an agent's reservations. It reads outside the
// caller's transaction.
func (m *SQLManager) Holder(ctx context.Context, sessionID, agent string) (Holder, error) {
	h := Holder{SessionID: strings.TrimSpace(sessionID), Agent: strings.TrimSpace(agent)}
	if h.SessionID == "" || h.Agent == "" {
		return Holder{}, ErrSessionNotFound
	}
	var err error
	h.ProjectDir, err = m.store.projectDir(ctx, h.SessionID)
	return h, err
}

// Reserve records path locks for an agent on a session plane. An error reserves
// nothing.
func (m *SQLManager) Reserve(ctx context.Context, sessionID string, paths []string, agent string) (*ReservationResult, error) {
	h, err := m.Holder(ctx, sessionID, agent)
	if err != nil {
		return nil, err
	}
	var out *ReservationResult
	err = db.InTx(ctx, m.store.db, m.store.queries, nil, func(_ *db.Queries, tx *sql.Tx) error {
		var err error
		out, err = m.ReserveTx(ctx, tx, h, paths)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReserveTx reserves paths in the caller's transaction. A path that another
// worker holds is blocked.
func (m *SQLManager) ReserveTx(ctx context.Context, tx *sql.Tx, h Holder, paths []string) (*ReservationResult, error) {
	store := m.store.within(tx)
	out := &ReservationResult{ProjectDir: h.ProjectDir}
	for _, raw := range paths {
		path, err := NormalizeRelativePath(raw)
		if err != nil {
			return nil, err
		}
		holder, err := store.ReservationHolder(ctx, h.ProjectDir, path, h.Agent)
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
		added, err := store.InsertReservation(ctx, h.SessionID, h.Agent, path)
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
	h, err := m.Holder(ctx, sessionID, agent)
	if err != nil {
		return err
	}
	return db.InTx(ctx, m.store.db, m.store.queries, nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := m.ReleaseTx(ctx, tx, h, paths)
		return err
	})
}

// ReleaseTx releases paths in the caller's transaction and returns those that
// the agent held.
func (m *SQLManager) ReleaseTx(ctx context.Context, tx *sql.Tx, h Holder, paths []string) ([]string, error) {
	store := m.store.within(tx)
	var released []string
	for _, raw := range paths {
		path, err := NormalizeRelativePath(raw)
		if err != nil {
			return nil, err
		}
		held, err := store.DeleteReservation(ctx, h.SessionID, h.Agent, path)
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
	if _, err := m.store.projectDir(ctx, sessionID); err != nil {
		return nil, err
	}
	return m.store.ListActiveReservations(ctx, sessionID)
}
