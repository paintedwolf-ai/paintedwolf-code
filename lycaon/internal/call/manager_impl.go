package call

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// SQLManager implements CallManager against SQLite call_* tables.
type SQLManager struct {
	store *SQLStore
}

// NewSQLManager constructs a CallManager backed by call_* tables.
func NewSQLManager(database db.Handle, sessions SessionLookup) *SQLManager {
	return &SQLManager{store: NewSQLStore(database, sessions)}
}

// Reserve records path locks for an agent on a session plane.
func (m *SQLManager) Reserve(ctx context.Context, sessionID string, paths []string, agent string) (*ReservationResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	agent = strings.TrimSpace(agent)
	if sessionID == "" || agent == "" {
		return nil, ErrSessionNotFound
	}
	projectDir, err := m.store.projectDir(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	normalized := make([]string, 0, len(paths))
	for _, raw := range paths {
		path, err := NormalizeRelativePath(raw)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, path)
	}
	out := &ReservationResult{}
	if len(normalized) == 0 {
		return out, nil
	}
	err = db.InTx(ctx, m.store.database, m.store.queries, nil, func(qtx *db.Queries, _ *sql.Tx) error {
		now := timelayout.Format(time.Now().UTC())
		for _, path := range normalized {
			holder, err := qtx.GetCallReservationHolder(ctx, db.GetCallReservationHolderParams{
				Path:        path,
				ExceptAgent: agent,
				ProjectDir:  projectDir,
			})
			if err != nil && !db.IsNoRows(err) {
				return err
			}
			if strings.TrimSpace(holder) != "" {
				out.Blocked = append(out.Blocked, path)
				continue
			}
			if err := qtx.InsertCallReservation(ctx, db.InsertCallReservationParams{
				Path:      path,
				Agent:     agent,
				SessionID: db.NullString(sessionID),
				CreatedAt: now,
			}); err != nil {
				return err
			}
			out.Reserved = append(out.Reserved, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Release deletes one or more path reservations for an agent.
func (m *SQLManager) Release(ctx context.Context, sessionID string, paths []string, agent string) error {
	sessionID = strings.TrimSpace(sessionID)
	agent = strings.TrimSpace(agent)
	if sessionID == "" || agent == "" {
		return ErrSessionNotFound
	}
	if _, err := m.store.projectDir(ctx, sessionID); err != nil {
		return err
	}
	normalized := make([]string, 0, len(paths))
	for _, raw := range paths {
		path, err := NormalizeRelativePath(raw)
		if err != nil {
			return err
		}
		normalized = append(normalized, path)
	}
	if len(normalized) == 0 {
		return nil
	}
	return db.InTx(ctx, m.store.database, m.store.queries, nil, func(qtx *db.Queries, _ *sql.Tx) error {
		for _, path := range normalized {
			if err := qtx.DeleteCallReservation(ctx, db.DeleteCallReservationParams{
				SessionID: db.NullString(sessionID),
				Agent:     agent,
				Path:      path,
			}); err != nil {
				return err
			}
		}
		return nil
	})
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
