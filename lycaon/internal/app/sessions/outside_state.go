package sessions

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

// outsideState identifies what can change for a session without a call of its own.
type outsideState struct {
	queries  *db.Queries
	sessions interface {
		Get(ctx context.Context, id string) (*api.Session, error)
	}
	files *verification.Service
}

func (s outsideState) read(ctx context.Context, sessionID string) (string, bool, error) {
	if s.files == nil {
		return "", false, nil
	}
	recorded, err := s.queries.SessionOutsideState(ctx, sessionID)
	if err != nil {
		return "", false, fmt.Errorf("read what changed for the session: %w", err)
	}
	sess, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		return "", false, fmt.Errorf("read the session: %w", err)
	}
	files, known, err := s.files.FolderContents(ctx, sess)
	if err != nil {
		return "", false, fmt.Errorf("read the session's folders: %w", err)
	}
	if !known {
		return "", false, nil
	}
	encoded, err := json.Marshal(struct {
		Recorded db.SessionOutsideStateRow
		Files    []string
	}{recorded, files})
	return string(encoded), true, err
}
