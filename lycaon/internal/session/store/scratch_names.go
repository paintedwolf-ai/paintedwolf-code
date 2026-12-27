package store

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scratch"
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

func (s *sqlSessions) WorkAreas(ctx context.Context, rootID string) ([]scratch.WorkArea, error) {
	if rootID == "" {
		return workAreas(s.core.queries.ListSessionWorkAreas(ctx))
	}
	return workAreas(s.core.queries.ListChatWorkAreas(ctx, rootID))
}

func workAreas[T db.ListSessionWorkAreasRow | db.ListChatWorkAreasRow](rows []T, err error) ([]scratch.WorkArea, error) {
	if err != nil {
		return nil, err
	}
	areas := make([]scratch.WorkArea, len(rows))
	for i, row := range rows {
		areas[i] = scratch.WorkArea(row)
	}
	return areas, nil
}
