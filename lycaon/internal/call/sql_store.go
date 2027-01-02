package call

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// SessionLookup resolves session rows for project binding.
type SessionLookup interface {
	ProjectDir(ctx context.Context, sessionID string) (string, error)
}

// SQLStore persists call reservations.
type SQLStore struct {
	Sessions SessionLookup

	database db.Handle
	queries  *db.Queries
}

// NewSQLStore constructs a reservation store bound to database.
func NewSQLStore(database db.Handle, sessions SessionLookup) *SQLStore {
	return &SQLStore{Sessions: sessions, database: database, queries: db.New(database)}
}

func (s *SQLStore) projectDir(ctx context.Context, sessionID string) (string, error) {
	if s == nil || s.Sessions == nil {
		return "", ErrSessionNotFound
	}
	dir, err := s.Sessions.ProjectDir(ctx, sessionID)
	if err != nil {
		return "", err
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", ErrSessionNotFound
	}
	return dir, nil
}

// DeleteAllReservationsForAgent clears every reservation for an agent on a session.
func (s *SQLStore) DeleteAllReservationsForAgent(ctx context.Context, sessionID, agent string) error {
	return s.queries.DeleteAgentCallReservations(ctx, db.DeleteAgentCallReservationsParams{
		SessionID: db.NullString(sessionID),
		Agent:     agent,
	})
}

// ListActiveReservations returns path holds for a session ordered by path.
func (s *SQLStore) ListActiveReservations(ctx context.Context, sessionID string) ([]ActiveReservation, error) {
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
		path := r.Path
		agent := strings.TrimSpace(r.Agent)
		if path == "" || agent == "" {
			continue
		}
		out = append(out, ActiveReservation{Path: path, Agent: agent})
	}
	return out, nil
}
