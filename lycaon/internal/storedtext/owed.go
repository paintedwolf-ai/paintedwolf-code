package storedtext

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
)

// sweep is one pass over a chat.
type sweep struct {
	*Sweeper
	screen Screener
	chat   Chat
	// project is the same for every session of the chat.
	project string
	// kept is what the chat's record holds: the findings it names, or withheld
	// for one that cannot be opened now and must stay as it is.
	kept     string
	withheld bool
	// complete reports that every session was screened to the end.
	complete bool
}

// Sweep screens what a chat still owes and returns how many copies it rewrote.
// The store names the owed sessions before a text changes, so a pass that fails
// or is cut off is taken up later.
func (s *Sweeper) Sweep(ctx context.Context, chat Chat) (int, error) {
	s.mu.Lock()
	w := &sweep{Sweeper: s, screen: s.screen, chat: chat, complete: true}
	s.mu.Unlock()
	sessions, err := db.New(s.database).ListChatScreenings(ctx, chat.RootSessionID)
	if err != nil {
		return 0, err
	}
	if len(sessions) == 0 {
		return 0, nil
	}
	w.project = sessions[0].ProjectID
	if w.screen.Redact == nil {
		return w.each(ctx, sessions, func(ctx context.Context, session db.ListChatScreeningsRow, _ bool) (int, error) {
			return s.screenCopies(ctx, Pass{SessionID: session.ID, Generation: chat.Generation})
		})
	}
	if err := w.open(ctx); err != nil {
		return 0, err
	}
	now := w.evidence(ctx)
	var owed []db.ListChatScreeningsRow
	for _, session := range sessions {
		if session.Screened != now.Lasting || !w.sweptAgainst(session.ID, now) {
			owed = append(owed, session)
		}
	}
	if len(owed) == 0 {
		return 0, nil
	}
	if err := w.owe(ctx, owed); err != nil {
		return 0, err
	}
	return w.each(ctx, owed, func(ctx context.Context, session db.ListChatScreeningsRow, last bool) (int, error) {
		return w.session(ctx, session, sessions, last)
	})
}

func (w *sweep) each(ctx context.Context, sessions []db.ListChatScreeningsRow, screen func(context.Context, db.ListChatScreeningsRow, bool) (int, error)) (int, error) {
	rewritten := 0
	var failed error
	for i, session := range sessions {
		if err := ctx.Err(); err != nil {
			return rewritten, errors.Join(failed, err)
		}
		n, err := screen(w.chat.Attribute(ctx, session.ID), session, i == len(sessions)-1)
		rewritten += n
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("session %s: %w", session.ID, err))
		}
	}
	return rewritten, failed
}

func (w *sweep) evidence(ctx context.Context) Evidence {
	return w.screen.Evidence(ctx, w.project, w.chat.RootSessionID)
}

// sweptAgainst reports that this process screened the session against the found
// values too. The store cannot tell, because it only names what a restart
// restores.
func (w *sweep) sweptAgainst(sessionID string, now Evidence) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return now.Found == "" || w.found[sessionID] == now.Found
}

// open returns the chat's kept findings to memory, once in this process.
func (w *sweep) open(ctx context.Context) error {
	w.mu.Lock()
	opened := w.opened[w.chat.RootSessionID]
	w.mu.Unlock()
	if opened {
		return nil
	}
	sealed, err := db.New(w.database).GetSweepFindings(ctx, w.chat.RootSessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	w.withheld = !w.reopen(ctx, w.screen, w.chat.RootSessionID, sealed)
	return nil
}

// reopen reports whether the record may be replaced: it is in memory now, or
// no key opens it.
func (s *Sweeper) reopen(ctx context.Context, screen Screener, root string, sealed []byte) bool {
	if len(sealed) > 0 {
		if err := screen.Findings.Open(ctx, root, sealed); err != nil && !errors.Is(err, ErrUnreadable) {
			slog.WarnContext(ctx, "the findings of an unfinished secret sweep cannot be opened now", "error", err)
			return false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened[root] = true
	return true
}

// owe names the sessions and keeps what only memory knows about them.
func (w *sweep) owe(ctx context.Context, sessions []db.ListChatScreeningsRow) error {
	sealed, found := w.seal(ctx)
	return w.write(ctx, func(queries *db.Queries, _ *sql.Tx) error {
		for _, session := range sessions {
			if err := queries.OweStoredTextScreening(ctx, session.ID); err != nil {
				return err
			}
		}
		return w.keep(ctx, queries, sealed, found)
	})
}

// seal encrypts the chat's findings, or returns nothing where there are none or
// the vault is out of reach. The sweep goes on without a record then, and the
// next pass that runs tries again.
func (w *sweep) seal(ctx context.Context) ([]byte, string) {
	if w.withheld {
		return nil, ""
	}
	sealed, found, err := w.screen.Findings.Seal(ctx, w.project, w.chat.RootSessionID)
	if err != nil {
		slog.WarnContext(ctx, "an unfinished secret sweep could not keep its findings", "error", err)
		return nil, ""
	}
	return sealed, found
}

func (w *sweep) keep(ctx context.Context, queries *db.Queries, sealed []byte, found string) error {
	if len(sealed) == 0 {
		return nil
	}
	w.kept = found
	return queries.PutSweepFindings(ctx, db.PutSweepFindingsParams{RootSessionID: w.chat.RootSessionID, Found: sealed})
}

func (w *sweep) write(ctx context.Context, change func(*db.Queries, *sql.Tx) error) error {
	tx, err := w.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := change(db.New(tx), tx); err != nil {
		return err
	}
	return tx.Commit()
}

// session screens one session's copies. Taking the writer first lets a write
// that commits now land before the copies are read.
func (w *sweep) session(ctx context.Context, session db.ListChatScreeningsRow, all []db.ListChatScreeningsRow, last bool) (int, error) {
	// Named before use: a value found in between is only screened early.
	now := w.evidence(ctx)
	pass := Pass{
		SessionID: session.ID, Generation: w.chat.Generation,
		Redact: w.screen.Redact(ctx, session.ProjectID, session.ID), Blank: w.screen.Blank(ctx, session.ProjectID, session.ID),
	}
	var sealed []byte
	var found string
	if now.Found != w.kept {
		sealed, found = w.seal(ctx)
	}
	writing := false
	err := w.write(ctx, func(queries *db.Queries, _ *sql.Tx) error {
		running, err := queries.StartStoredTextScreening(ctx, session.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // The session was deleted and holds no copies.
		}
		writing = running != 0
		return errors.Join(err, w.keep(ctx, queries, sealed, found))
	})
	if err != nil {
		w.complete = false
		return 0, err
	}
	rewritten, failed := w.screenCopies(ctx, pass)
	// A turn that runs may still store text it screened before the newest
	// secret was known, so the session is owed another pass at its end.
	done := failed == nil && !writing && !w.withheld
	w.complete = w.complete && done
	ctx = context.WithoutCancel(ctx)
	if last && w.complete {
		return rewritten, w.finishChat(ctx, session, all, now)
	}
	return rewritten, errors.Join(failed, w.write(ctx, func(queries *db.Queries, _ *sql.Tx) error {
		return w.finish(ctx, queries, session, now, done)
	}))
}

// finish records what the session was screened against, or that it is owed.
func (w *sweep) finish(ctx context.Context, queries *db.Queries, session db.ListChatScreeningsRow, swept Evidence, done bool) error {
	if !done {
		swept = Evidence{}
	}
	if err := queries.EndStoredTextScreening(ctx, db.EndStoredTextScreeningParams{Screened: swept.Lasting, SessionID: session.ID}); err != nil {
		return err
	}
	w.noteSwept(session.ID, swept)
	return nil
}

func (w *sweep) noteSwept(sessionID string, evidence Evidence) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.found[sessionID] = evidence.Found
}

// finishChat ends the last session's pass and lets go of the findings in the
// same transaction. They stay when a newer one is known, whose own pass follows,
// and while a row that is still open holds one of them.
func (w *sweep) finishChat(ctx context.Context, session db.ListChatScreeningsRow, all []db.ListChatScreeningsRow, swept Evidence) error {
	waits := false
	if swept.Found != "" {
		var err error
		if waits, err = w.openRowHolds(ctx, all); err != nil {
			return err
		}
	}
	dropped := int64(0)
	err := w.write(ctx, func(queries *db.Queries, tx *sql.Tx) error {
		w.noteSwept(session.ID, swept)
		// A newer finding is owed a pass of its own, and one that an open row
		// holds is owed one until a record keeps it.
		done := w.nothingNewer(ctx, all) && (!waits || w.kept != "")
		if err := w.finish(ctx, queries, session, swept, done); err != nil || !done {
			return err
		}
		if !waits {
			var err error
			dropped, err = queries.DropSweepFindings(ctx, w.chat.RootSessionID)
			return err
		}
		// The rows may have ended since they were read.
		if database, ok := w.database.(*db.Store); ok {
			return database.ReleaseFindings(ctx, tx)
		}
		return nil
	})
	if err == nil && dropped > 0 {
		w.dropOldPages()
	}
	return err
}

// nothingNewer reports that every session was screened against all that is
// known now.
func (w *sweep) nothingNewer(ctx context.Context, all []db.ListChatScreeningsRow) bool {
	now := w.evidence(ctx)
	return !slices.ContainsFunc(all, func(session db.ListChatScreeningsRow) bool { return !w.sweptAgainst(session.ID, now) })
}

// openRowHolds reports a secret in a row that the write which ends it will
// screen.
func (w *sweep) openRowHolds(ctx context.Context, all []db.ListChatScreeningsRow) (bool, error) {
	for _, session := range all {
		pass := Pass{SessionID: session.ID, Redact: w.screen.Redact(w.chat.Attribute(ctx, session.ID), session.ProjectID, session.ID)}
		for name, table := range Declared().Tables {
			for _, rows := range table.Screened {
				if len(rows.Settled) == 0 {
					continue
				}
				keys, err := w.primaryKey(ctx, name)
				if err != nil {
					return false, err
				}
				if held, err := w.hits(ctx, name, keys, rows.columns(), rows, rows.open(), pass); err != nil || len(held) > 0 {
					return true, err
				}
			}
		}
	}
	return false, nil
}

// Reopen returns the findings of all unfinished sweeps to memory after a start.
func (s *Sweeper) Reopen(ctx context.Context) error {
	s.mu.Lock()
	screen := s.screen
	s.mu.Unlock()
	kept, err := db.New(s.database).ListSweepFindings(ctx)
	if err != nil {
		return err
	}
	for _, record := range kept {
		s.reopen(ctx, screen, record.SessionID, record.Found)
	}
	return nil
}

// Unscreened lists the chats of a project with a session that was not screened
// to the end against what is known now.
func (s *Sweeper) Unscreened(ctx context.Context, projectID string) ([]string, error) {
	s.mu.Lock()
	screen := s.screen
	s.mu.Unlock()
	return db.New(s.database).ListUnscreenedChats(ctx, db.ListUnscreenedChatsParams{
		ProjectID: projectID, Screened: screen.Evidence(ctx, projectID, "").Lasting,
	})
}

// OwedNow returns the chat of a session when it is owed a pass and none of its
// turns is running.
func (s *Sweeper) OwedNow(ctx context.Context, sessionID string) (string, bool, error) {
	root, err := db.New(s.database).GetSettledOwedChat(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return root, err == nil, err
}
