package store

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

func (s *sqlSessions) NameFor(ctx context.Context, sessionID string) (string, bool, error) {
	name, err := s.core.queries.SessionScratchName(ctx, sessionID)
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return name, err == nil, err
}

func (s *sqlSessions) SessionFor(ctx context.Context, name string) (string, bool, error) {
	id, err := s.core.queries.SessionByScratchName(ctx, name)
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return id, err == nil, err
}

func (s *sqlSessions) ListSessionWorkAreaNames(ctx context.Context) ([]string, error) {
	return s.core.queries.ListSessionWorkAreaNames(ctx)
}
