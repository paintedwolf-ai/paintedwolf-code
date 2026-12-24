package storedtext

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lycaon/lycaon/internal/db"
)

// started is what a pass found when it began.
type started struct {
	lasting, passing string
	redact, blank    func(string) string
	// current reports that this evidence was screened to the end before.
	current bool
	// writing reports a running turn, which may still store text it screened
	// before the newest secret was known.
	writing bool
}

// begin records the pass as owed before it changes anything, so a pass that
// fails or is cut off is taken up later. It takes the writer: a write that is
// committing now lands before the pass reads.
func (s *Sweeper) begin(ctx context.Context, sessionID string) (started, error) {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return started{}, err
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	session, err := queries.GetStoredTextScreening(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return started{current: true}, nil
	}
	if err != nil {
		return started{}, err
	}
	out := started{writing: session.Writing != 0}
	s.mu.Lock()
	screen, passing := s.screen, s.passing[sessionID]
	s.mu.Unlock()
	if screen.Redact == nil {
		return out, nil
	}
	// Named before use: a value learned in between is only screened early.
	out.lasting, out.passing = screen.Evidence(ctx, session.ProjectID, sessionID)
	if session.Owed == 0 && session.Screened == out.lasting && (out.passing == "" || out.passing == passing) {
		out.current = true
		return out, nil
	}
	out.redact, out.blank = screen.Redact(ctx, session.ProjectID, sessionID), screen.Blank(ctx, session.ProjectID, sessionID)
	if err := queries.PutStoredTextScreening(ctx, db.PutStoredTextScreeningParams{SessionID: sessionID, Screened: session.Screened, Owed: 1}); err != nil {
		return started{}, err
	}
	return out, tx.Commit()
}

// finish records the evidence as screened. The session stays owed one more pass
// while a turn is writing.
func (s *Sweeper) finish(ctx context.Context, sessionID string, pass started) error {
	if pass.redact == nil {
		return nil
	}
	owed := int64(0)
	if pass.writing {
		owed = 1
	}
	err := db.New(s.database).PutStoredTextScreening(ctx, db.PutStoredTextScreeningParams{
		SessionID: sessionID, Screened: pass.lasting, Owed: owed,
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.passing[sessionID] = pass.passing
	return nil
}

// Owed lists the chats with a session that no pass has finished.
func (s *Sweeper) Owed(ctx context.Context) ([]string, error) {
	return db.New(s.database).ListOwedStoredTextScreenings(ctx)
}

// OwedNow returns the chat of a session when it is owed a pass and none of its
// turns is running.
func (s *Sweeper) OwedNow(ctx context.Context, sessionID string) (string, bool, error) {
	root, err := db.New(s.database).GetSettledOwedStoredTextScreening(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return root, err == nil, err
}
