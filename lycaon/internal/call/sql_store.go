package call

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// SQLStore persists call reservations.
type SQLStore struct {
	database db.Handle
	queries  *db.Queries
}

// NewSQLStore constructs a reservation store bound to database.
func NewSQLStore(database db.Handle) *SQLStore {
	return &SQLStore{database: database, queries: db.New(database)}
}

// within returns the store on a caller's transaction.
func (s *SQLStore) within(tx *sql.Tx) *SQLStore {
	in := *s
	in.queries = s.queries.WithTx(tx)
	return &in
}

// InsertReservation records a path reservation for an agent on a session and
// reports whether it was new.
func (s *SQLStore) InsertReservation(ctx context.Context, sessionID, agent, rootID, path string) (bool, error) {
	n, err := s.queries.InsertCallReservation(ctx, db.InsertCallReservationParams{
		RootID:    rootID,
		Path:      path,
		Agent:     agent,
		SessionID: db.NullString(sessionID),
		CreatedAt: timelayout.Format(time.Now().UTC()),
	})
	return n > 0, err
}

// ReservationHolder returns another agent that holds the path in this root, a
// folder above it or anything below it, and the path that it holds.
func (s *SQLStore) ReservationHolder(ctx context.Context, rootID, path, exceptAgent string) (agent, held string, err error) {
	holder, err := s.queries.GetCallReservationHolder(ctx, db.GetCallReservationHolderParams{
		Path:        path,
		ExceptAgent: exceptAgent,
		RootID:      rootID,
	})
	if db.IsNoRows(err) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(holder.Agent), holder.Path, nil
}

// DeleteReservation removes one reservation row and reports whether it was there.
func (s *SQLStore) DeleteReservation(ctx context.Context, sessionID, agent, rootID, path string) (bool, error) {
	n, err := s.queries.DeleteCallReservation(ctx, db.DeleteCallReservationParams{
		SessionID: db.NullString(sessionID),
		Agent:     agent,
		RootID:    rootID,
		Path:      path,
	})
	return n > 0, err
}

// DeleteAllReservationsForAgent clears every reservation for an agent on a session.
func (s *SQLStore) DeleteAllReservationsForAgent(ctx context.Context, sessionID, agent string) error {
	return s.queries.DeleteAgentCallReservations(ctx, db.DeleteAgentCallReservationsParams{
		SessionID: db.NullString(sessionID),
		Agent:     agent,
	})
}

// ListActiveReservations returns path holds for a session ordered by path.
func (s *SQLStore) ListActiveReservations(ctx context.Context, sessionID string, scope folderScope) ([]ActiveReservation, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.queries.ListActiveCallReservations(ctx, db.NullString(sessionID))
	if err != nil {
		return nil, err
	}
	var out []ActiveReservation
	for _, r := range rows {
		holder := scope
		if r.WorkspaceRootID.Valid {
			holder.active = r.WorkspaceRootID.String
		}
		path, err := holder.display(r.RootID, r.Path)
		if err != nil {
			return nil, err
		}
		agent := strings.TrimSpace(r.Agent)
		if path == "" || agent == "" {
			continue
		}
		out = append(out, ActiveReservation{RootID: r.RootID, Path: path, Agent: agent})
	}
	return out, nil
}
