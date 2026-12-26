// Package outputspace keeps what a chat's calls stored within one limit: the
// text kept longest makes room for new ones.
package outputspace

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
)

// State says what is left of a kept text. Its row stays through every state.
type State string

const (
	// StatePresent marks a text that is on disk.
	StatePresent State = "present"
	// StateReleasing marks a text given up for newer ones that may still be on disk.
	StateReleasing State = "releasing"
	// StateReleased marks a text of which only the row is left.
	StateReleased State = "released"
)

// Limits divides the space of one chat.
type Limits struct {
	// Total bounds everything on disk: kept texts and the files of running programs.
	Total int64
	// Result is left free by running programs, so that they cannot keep the
	// largest single text from being stored.
	Result int64
	// Start is left free by kept texts, so that the next command can start.
	Start int64
}

// Remover deletes the files of one kept text. It may be repeated.
type Remover func(ctx context.Context, id string) error

// Space accounts for one chat. Kept texts are rows; what running programs hold
// and what is being stored are reservations here. One lock covers every change.
type Space struct {
	database db.Handle
	session  string
	limits   Limits

	mu      sync.Mutex
	remove  Remover
	running int64
	storing int64
	// kept is what the rows held when they were last counted, -1 after a new one.
	kept int64
}

// New describes a chat's space. Nothing can be released until Connect. Without a
// database there are no kept texts to count.
func New(database db.Handle, sessionID string, limits Limits) *Space {
	return &Space{database: database, session: sessionID, limits: limits, kept: -1}
}

// Connect names the deletion of files and finishes what a stop interrupted.
// Files that cannot be deleted now stay counted and are tried again later.
func (s *Space) Connect(ctx context.Context, remove Remover) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove = remove
	return s.finishUnfinished(ctx)
}

func (s *Space) finishUnfinished(ctx context.Context) error {
	if s.database == nil || s.remove == nil {
		return nil
	}
	items, err := s.list(ctx, unfinishedSQL)
	if err != nil {
		return fmt.Errorf("list output that was being released: %w", err)
	}
	s.finish(ctx, items)
	return nil
}

// LimitError reports a request that finds no room even after every text that
// may go has gone.
type LimitError struct{ Maximum, Observed int64 }

func (e *LimitError) Error() string {
	return fmt.Sprintf("output space of the chat exceeded: %d > %d", e.Observed, e.Maximum)
}

// ReserveRunning admits working files of a running program, making room if
// needed.
func (s *Space) ReserveRunning(ctx context.Context, bytes int64) (func(), error) {
	return s.reserveRunning(ctx, bytes, true)
}

// ReserveFreeRunning admits working files of a running program only from free
// room, never releasing kept output.
func (s *Space) ReserveFreeRunning(ctx context.Context, bytes int64) (func(), error) {
	return s.reserveRunning(ctx, bytes, false)
}

func (s *Space) reserveRunning(ctx context.Context, bytes int64, allowEvict bool) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitRunningLocked(ctx, bytes, allowEvict); err != nil {
		return nil, err
	}
	return s.singleRelease(&s.running, bytes), nil
}

// ReserveText admits text that is cut where the room ends, making room if
// needed. The room that starts the next command stays free.
func (s *Space) ReserveText(ctx context.Context, bytes int64) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitLocked(ctx, &s.storing, s.limits.Total-s.limits.Start, bytes, true); err != nil {
		return nil, err
	}
	return s.singleRelease(&s.storing, bytes), nil
}

// ReserveFreeText admits text only from free room, never releasing kept output.
// The room that starts the next command stays free.
func (s *Space) ReserveFreeText(ctx context.Context, bytes int64) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitLocked(ctx, &s.storing, s.limits.Total-s.limits.Start, bytes, false); err != nil {
		return nil, err
	}
	return s.singleRelease(&s.storing, bytes), nil
}

// ReserveEntry admits what a call cannot go on without, making room if needed.
func (s *Space) ReserveEntry(ctx context.Context, bytes int64) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitLocked(ctx, &s.storing, s.limits.Total, bytes, true); err != nil {
		return nil, err
	}
	return s.singleRelease(&s.storing, bytes), nil
}

// ReserveFreeEntry admits entry bytes only from free room, never releasing kept
// output.
func (s *Space) ReserveFreeEntry(ctx context.Context, bytes int64) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitLocked(ctx, &s.storing, s.limits.Total, bytes, false); err != nil {
		return nil, err
	}
	return s.singleRelease(&s.storing, bytes), nil
}

func (s *Space) admitRunningLocked(ctx context.Context, bytes int64, allowEvict bool) error {
	most := max(int64(0), s.limits.Total-s.limits.Result-s.limits.Start)
	if bytes < 0 || s.running+bytes > most {
		return &LimitError{Maximum: most, Observed: s.running + bytes}
	}
	return s.admitLocked(ctx, &s.running, s.limits.Total, bytes, allowEvict)
}

func (s *Space) admitLocked(ctx context.Context, account *int64, ceiling, bytes int64, allowEvict bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reserved := s.running + s.storing + bytes
	if bytes < 0 || reserved > ceiling {
		return &LimitError{Maximum: ceiling, Observed: reserved}
	}
	var err error
	if allowEvict {
		err = s.makeRoom(ctx, ceiling, reserved)
	} else {
		err = s.freeRoom(ctx, ceiling, reserved)
	}
	if err != nil {
		return err
	}
	*account += bytes
	return nil
}

func (s *Space) singleRelease(account *int64, bytes int64) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			*account -= bytes
			if account == &s.storing {
				s.kept = -1 // a row may count these bytes now
			}
		})
	}
}

// Hold is one multi-part reservation in a Space. All parts are given back
// together under Space.mu, either on Close or atomically with a durable commit
// in Settle.
type Hold struct {
	space   *Space
	account *int64
	bytes   int64
}

// NewRunningHold opens a multi-part reservation for a running program's working files.
func (s *Space) NewRunningHold() *Hold {
	return &Hold{space: s, account: &s.running}
}

// NewKeptHold opens a multi-part reservation for one text being stored.
func (s *Space) NewKeptHold() *Hold {
	return &Hold{space: s, account: &s.storing}
}

func (h *Hold) ReserveRunning(ctx context.Context, bytes int64) error {
	return h.reserveRunning(ctx, bytes, true)
}

func (h *Hold) ReserveFreeRunning(ctx context.Context, bytes int64) error {
	return h.reserveRunning(ctx, bytes, false)
}

func (h *Hold) reserveRunning(ctx context.Context, bytes int64, allowEvict bool) error {
	s := h.space
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitRunningLocked(ctx, bytes, allowEvict); err != nil {
		return err
	}
	h.bytes += bytes
	return nil
}

func (h *Hold) ReserveText(ctx context.Context, bytes int64) error {
	return h.reserveStoring(ctx, h.space.limits.Total-h.space.limits.Start, bytes, true)
}

func (h *Hold) ReserveFreeText(ctx context.Context, bytes int64) error {
	return h.reserveStoring(ctx, h.space.limits.Total-h.space.limits.Start, bytes, false)
}

func (h *Hold) ReserveEntry(ctx context.Context, bytes int64) error {
	return h.reserveStoring(ctx, h.space.limits.Total, bytes, true)
}

func (h *Hold) ReserveFreeEntry(ctx context.Context, bytes int64) error {
	return h.reserveStoring(ctx, h.space.limits.Total, bytes, false)
}

func (h *Hold) reserveStoring(ctx context.Context, ceiling, bytes int64, allowEvict bool) error {
	s := h.space
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.admitLocked(ctx, &s.storing, ceiling, bytes, allowEvict); err != nil {
		return err
	}
	h.bytes += bytes
	return nil
}

// Settle commits the durable record and releases every part of the Hold as one
// step under Space.mu. persist must open its database transaction inside the
// callback so Space.mu is always taken before any database lock. If persist
// fails, the reservation stays intact.
func (h *Hold) Settle(persist func() error) error {
	if h == nil || h.space == nil {
		return persist()
	}
	s := h.space
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := persist(); err != nil {
		return err
	}
	h.releaseLocked()
	return nil
}

// Close releases every part of the Hold in one step under Space.mu.
func (h *Hold) Close() {
	if h == nil || h.space == nil {
		return
	}
	s := h.space
	s.mu.Lock()
	defer s.mu.Unlock()
	h.releaseLocked()
}

func (h *Hold) releaseLocked() {
	if h.bytes == 0 {
		return
	}
	*h.account -= h.bytes
	h.bytes = 0
	if h.account == &h.space.storing {
		h.space.kept = -1
	}
}

// freeRoom reports whether reserved bytes already fit beside kept output
// without releasing anything.
func (s *Space) freeRoom(ctx context.Context, ceiling, reserved int64) error {
	if s.database == nil || s.kept >= 0 && s.kept+reserved <= ceiling {
		return nil
	}
	if err := s.database.QueryRowContext(ctx, keptSQL, s.session).Scan(&s.kept); err != nil {
		s.kept = -1
		return fmt.Errorf("count the chat's kept output: %w", err)
	}
	if s.kept+reserved <= ceiling {
		return nil
	}
	return &LimitError{Maximum: ceiling, Observed: s.kept + reserved}
}

// makeRoom gives up the texts kept longest until the rest fits beside reserved
// bytes. When giving up all of them would not do, it gives up none.
func (s *Space) makeRoom(ctx context.Context, ceiling, reserved int64) error {
	var limit *LimitError
	if err := s.freeRoom(ctx, ceiling, reserved); err == nil || !errors.As(err, &limit) {
		return err
	}
	if err := s.finishUnfinished(ctx); err != nil {
		return err
	}
	if err := s.database.QueryRowContext(ctx, keptSQL, s.session).Scan(&s.kept); err != nil {
		s.kept = -1
		return fmt.Errorf("count the chat's kept output: %w", err)
	}
	if s.kept+reserved <= ceiling {
		return nil
	}
	oldest, err := s.list(ctx, oldestSQL)
	if err != nil {
		return fmt.Errorf("list the chat's oldest output: %w", err)
	}
	if s.remove == nil {
		oldest = nil
	}
	for len(oldest) > 0 && s.kept+reserved > ceiling {
		var chosen []item
		freed := int64(0)
		for _, next := range oldest {
			if s.kept-freed+reserved <= ceiling {
				break
			}
			chosen, freed = append(chosen, next), freed+next.bytes
		}
		if s.kept-freed+reserved > ceiling {
			break
		}
		oldest = oldest[len(chosen):]
		if err := s.mark(ctx, chosen); err != nil {
			return err
		}
		s.finish(ctx, chosen)
	}
	if s.kept+reserved > ceiling {
		return &LimitError{Maximum: ceiling, Observed: s.kept + reserved}
	}
	return nil
}

type item struct {
	id    string
	bytes int64
}

func (s *Space) list(ctx context.Context, query string) ([]item, error) {
	rows, err := s.database.QueryContext(ctx, query, s.session)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []item
	for rows.Next() {
		var next item
		if err := rows.Scan(&next.id, &next.bytes); err != nil {
			return nil, err
		}
		items = append(items, next)
	}
	return items, errors.Join(rows.Err(), rows.Close())
}

func (s *Space) mark(ctx context.Context, items []item) error {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].id
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if _, err := s.database.ExecContext(ctx, `UPDATE invocation_program_outputs SET state = 'releasing'
		WHERE id IN (SELECT value FROM json_each(?))`, string(encoded)); err != nil {
		return fmt.Errorf("mark output for release: %w", err)
	}
	return nil
}

// finish deletes the files of marked texts. A row says released last, so that a
// stop before then leaves work the next start finds.
func (s *Space) finish(ctx context.Context, items []item) {
	ctx = context.WithoutCancel(ctx)
	for _, gone := range items {
		err := s.remove(ctx, gone.id)
		if err == nil {
			_, err = s.database.ExecContext(ctx, `UPDATE invocation_program_outputs SET state = 'released', retained_bytes = 0 WHERE id = ?`, gone.id)
		}
		if err != nil {
			slog.WarnContext(ctx, "released output is still on disk", "session_id", s.session, "output_id", gone.id, "error", err)
			continue
		}
		if s.kept >= 0 {
			s.kept -= gone.bytes
		}
	}
}

// Released reports whether a published copy, named by its path in the chat's
// output folder, was given up for newer output.
func (s *Space) Released(ctx context.Context, program, execution, stream string) (bool, error) {
	if s.database == nil {
		return false, nil
	}
	var state State
	err := s.database.QueryRowContext(ctx, `SELECT o.state
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id = o.program_id
		JOIN invocation_receipts i ON i.id = p.parent_receipt_id
		WHERE i.session_id = ? AND o.program_id = ? AND COALESCE(o.execution_id, '') = ? AND o.stream = ?`,
		s.session, program, execution, stream).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return state == StateReleasing || state == StateReleased, err
}

//go:embed kept.sql
var keptSQL string

//go:embed oldest.sql
var oldestSQL string

//go:embed unfinished.sql
var unfinishedSQL string
