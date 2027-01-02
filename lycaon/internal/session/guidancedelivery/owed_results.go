package guidancedelivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// OwedNotice is what an opening says about one owed result.
type OwedNotice struct {
	Anchor   anchor.ID
	Envelope anchor.Envelope
	// Covers lists the entry's rows the notice describes; nil means all of them.
	Covers []owedresults.Occurrence
	// Gone lists rows whose source no longer exists. Unread reports rows that
	// could not be read; they stay owed.
	Gone   []owedresults.Occurrence
	Unread error
	// Shortened is the envelope with about cut bytes less text, and the rows it
	// still accounts for; nil for a notice that can leave nothing out.
	Shortened func(cut int) (anchor.Envelope, []owedresults.Occurrence)
	// WorkerJob, Result, Worker and DecisionPending are the round's live state.
	WorkerJob       string
	Result          map[string]any
	Worker          *kick.WorkerObservation
	DecisionPending bool
	// ActionGroup names what the notice asks for. An opening asks once for all
	// its notices of a group; one without a group always asks.
	ActionGroup string
}

// OwedEntry is one open row an opening describes.
type OwedEntry struct {
	owedresults.Row
	// Standing was read with the row; empty for a row that is no worker result.
	Standing workerstate.ResultStanding
	// EarlierRounds are the worker's rounds the same notice accounts for.
	EarlierRounds []int
	// Covers lists every row the message accounts for, this one included.
	Covers []owedresults.Occurrence
}

// OwedPresenter describes an owed result from the source's own record. A notice
// without an anchor leaves the result owed: another message is showing it.
type OwedPresenter func(ctx context.Context, sessionID string, entry OwedEntry) (OwedNotice, error)

// PresentOwed installs the presenter for a kind. A kind without one stays owed.
func (m *Service) PresentOwed(kind owedresults.Kind, present OwedPresenter) {
	if m.presenters == nil {
		m.presenters = map[owedresults.Kind]OwedPresenter{}
	}
	m.presenters[kind] = present
}

// SetOwedResults sets the database holding the owed rows.
func (m *Service) SetOwedResults(database db.Handle) { m.owed = database }

// JobOwed reports whether the session was ever owed the job's result.
func (m *Service) JobOwed(ctx context.Context, sessionID, jobID string) (bool, error) {
	if m == nil || m.owed == nil {
		return false, nil
	}
	return owedresults.JobRecorded(ctx, m.owed, sessionID, jobID)
}

// OwedRow is an open owed row paired with its per-row store standing state.
type OwedRow struct {
	owedresults.Row
	StandingState workeroutcomes.JobStanding
}

// OwedStandings lists the session's open rows an opening can show, with what
// each finished worker result among them asks of the session, read from one
// state of the store. Per-row gone or unreadable standings stay on their rows;
// only an error of the whole read returns an error.
func (m *Service) OwedStandings(ctx context.Context, sessionID string) ([]OwedRow, error) {
	if m == nil || m.owed == nil {
		return nil, nil
	}
	tx, err := m.owed.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := m.owedRows(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	var jobs []string
	for _, row := range rows {
		if row.Kind == owedresults.KindWorkerResult {
			jobs = append(jobs, row.SourceID)
		}
	}
	standings, err := workeroutcomes.ReadResultStandings(ctx, tx, jobs)
	if err != nil {
		return nil, err
	}
	out := make([]OwedRow, len(rows))
	for i, row := range rows {
		out[i] = OwedRow{Row: row}
		if row.Kind == owedresults.KindWorkerResult {
			out[i].StandingState = standings[row.SourceID]
		}
	}
	return out, nil
}

// CloseGone closes the row of a source that no longer exists, so it neither
// starts a turn nor waits for one.
func (m *Service) CloseGone(ctx context.Context, sessionID string, gone owedresults.Occurrence) error {
	slog.WarnContext(ctx, "an owed result has lost its source", "session_id", sessionID, "kind", gone.Kind, "source_id", gone.SourceID)
	return owedresults.CloseGone(ctx, m.owed, sessionID, gone)
}

func (m *Service) owedRows(ctx context.Context, conn db.DBTX, sessionID string) ([]owedresults.Row, error) {
	rows, err := owedresults.Open(ctx, conn, sessionID)
	if err != nil {
		return nil, err
	}
	shown := rows[:0]
	for _, row := range rows {
		if row.Showable && m.presenters[row.Kind] != nil {
			shown = append(shown, row)
		}
	}
	return shown, nil
}

// owedEntries gives each worker one entry, for its latest readable round,
// each subscription one for all its fires, and all ended commands one together.
func owedEntries(rows []OwedRow) []OwedEntry {
	entries := make([]OwedEntry, 0, len(rows))
	byWorker := map[string]int{}
	byHandle := map[string]int{}
	commands := -1
	for _, row := range rows {
		if row.Handle != "" {
			if at, seen := byHandle[row.Handle]; seen {
				entries[at].Covers = append(entries[at].Covers, row.Occurrence)
				continue
			}
			byHandle[row.Handle] = len(entries)
		}
		if row.Kind == owedresults.KindProcess && commands >= 0 {
			entries[commands].Covers = append(entries[commands].Covers, row.Occurrence)
			continue
		}
		if row.Kind == owedresults.KindProcess {
			commands = len(entries)
		}
		at, seen := byWorker[row.WorkerID]
		if row.WorkerID == "" || !seen {
			if row.WorkerID != "" {
				byWorker[row.WorkerID] = len(entries)
			}
			entries = append(entries, OwedEntry{Row: row.Row, Standing: row.StandingState.Standing, Covers: []owedresults.Occurrence{row.Occurrence}})
			continue
		}
		entry := &entries[at]
		entry.Covers = append(entry.Covers, row.Occurrence)
		earlier := row.Round
		if row.Round >= entry.Round {
			earlier, entry.Row, entry.Standing = entry.Round, row.Row, row.StandingState.Standing
		}
		if earlier != entry.Round {
			entry.EarlierRounds = append(entry.EarlierRounds, int(earlier))
		}
	}
	return entries
}

// errRowsChanged reports that a listed row closed before its message was stored.
var errRowsChanged = errors.New("an owed result closed before it was shown")

// deliverOwed records a message for every result the session is owed and closes
// the rows in the same transaction, except those the opening's own text shows.
// told reports that it recorded one, and unread what kept others from it.
func (m *Service) deliverOwed(ctx context.Context, sessionID string, shows map[owedresults.Kind][]string) (told bool, unread, err error) {
	for {
		rows, err := m.OwedStandings(ctx, sessionID)
		if err != nil {
			return false, nil, err
		}
		readable, unread := make([]OwedRow, 0, len(rows)), error(nil)
		for _, row := range withoutSources(rows, shows) {
			switch row.StandingState.Kind {
			case workeroutcomes.StandingGone:
				if err := m.CloseGone(ctx, sessionID, row.Occurrence); err != nil {
					return false, nil, err
				}
			case workeroutcomes.StandingUnreadable:
				unread = errors.Join(unread, row.StandingState.Err)
			default:
				readable = append(readable, row)
			}
		}
		if len(readable) == 0 {
			return false, unread, nil
		}
		live, parent, ok, err := m.renderContext(ctx, sessionID)
		if err != nil {
			return false, nil, fmt.Errorf("build owed result render context: %w", err)
		}
		if !ok {
			return false, unread, nil
		}
		// A closed row is no longer listed, so each pass has fewer rows left than
		// the one before.
		told, more, err := m.appendOwed(ctx, sessionID, owedEntries(readable), live, parent)
		if !errors.Is(err, errRowsChanged) {
			return told, errors.Join(unread, more), err
		}
	}
}

// appendOwed records the messages of the entries. A result that could not be
// read stays owed and is returned as unread.
func (m *Service) appendOwed(ctx context.Context, sessionID string, entries []OwedEntry, live kick.CoordinatorKickRenderContext, parent workeroutcomes.ParentReading) (told bool, unread, err error) {
	limit := 0
	if m.messageLimit != nil {
		if limit, err = m.messageLimit(ctx, sessionID); err != nil {
			return false, nil, fmt.Errorf("read message limit: %w", err)
		}
	}
	msgs := make([]api.Message, 0, len(entries))
	described := make([]OwedEntry, 0, len(entries))
	asked := map[string]bool{}
	for _, entry := range entries {
		notice, err := m.presenters[entry.Kind](ctx, sessionID, entry)
		if errors.Is(err, owedresults.ErrSourceGone) {
			if err := m.CloseGone(ctx, sessionID, entry.Occurrence); err != nil {
				return false, nil, err
			}
			// The entry may cover rows whose sources are still there.
			return false, nil, errRowsChanged
		}
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("describe owed %s %s: %w", entry.Kind, entry.SourceID, err))
			continue
		}
		for _, gone := range notice.Gone {
			if err := m.CloseGone(ctx, sessionID, gone); err != nil {
				return false, nil, err
			}
		}
		unread = errors.Join(unread, notice.Unread)
		if notice.Covers != nil {
			entry.Covers = notice.Covers
		}
		if notice.Anchor == "" || len(entry.Covers) == 0 {
			continue
		}
		view := live
		view.CompletedResult, view.DecisionPending, view.ObservedWorker = notice.Result, notice.DecisionPending, notice.Worker
		if jobID := finishingWorkerJobID(entry, notice); jobID != "" {
			view.WorkersInFlight = parent.ActiveRoundsExcluding(jobID)
		}
		view.SuppressGroupAction = asked[notice.ActionGroup]
		asked[notice.ActionGroup] = notice.ActionGroup != ""
		msg, shows, err := m.owedMessage(ctx, sessionID, notice, view, limit)
		if errors.Is(err, errCannotShorten) {
			unread = errors.Join(unread, fmt.Errorf("render owed %s %s: %w", entry.Kind, entry.SourceID, err))
			continue
		}
		if err != nil {
			return false, nil, fmt.Errorf("render owed %s %s: %w", entry.Kind, entry.SourceID, err)
		}
		if shows != nil {
			entry.Covers = shows
		}
		msgs, described = append(msgs, msg), append(described, entry)
	}
	if len(described) == 0 {
		return false, unread, nil
	}
	err = m.transcript.AppendWith(ctx, sessionID, func(tx *sql.Tx) error {
		for i, entry := range described {
			closed, err := owedresults.CloseTx(ctx, tx, sessionID, msgs[i].ID, entry.Covers)
			if err != nil {
				return err
			}
			if len(closed) != len(entry.Covers) {
				return errRowsChanged
			}
		}
		return nil
	}, msgs...)
	if err != nil {
		return false, nil, err
	}
	return true, unread, nil
}

// errCannotShorten reports a notice of several rows that stays too long.
var errCannotShorten = errors.New("the notice does not get shorter")

// owedMessage renders the notice within limit, when the notice can leave
// something out. shows names the rows a shortened message still accounts for.
func (m *Service) owedMessage(ctx context.Context, sessionID string, notice OwedNotice, view kick.CoordinatorKickRenderContext, limit int) (msg api.Message, shows []owedresults.Occurrence, err error) {
	render := func(envelope anchor.Envelope) error {
		rendered, err := m.anchors.Render(ctx, sessionID, notice.Anchor, envelope, view)
		if err != nil {
			return err
		}
		msg = hostKickMessage(uuid.NewString(), notice.Anchor.String(), rendered.Text, rendered.Parts, time.Now().UTC())
		msg.WorkerID = notice.WorkerJob
		return nil
	}
	if err := render(notice.Envelope); err != nil || limit <= 0 || notice.Shortened == nil {
		return msg, nil, err
	}
	// left counts the rows a round still shows. A round makes progress by
	// showing fewer rows or by showing them in less.
	for cut, left := 0, math.MaxInt; !transcript.ProjectsWithin(msg, limit); left = len(shows) {
		size := transcript.ProjectedBytes(msg)
		cut += size - limit
		var envelope anchor.Envelope
		envelope, shows = notice.Shortened(cut)
		if err := render(envelope); err != nil {
			return msg, nil, err
		}
		if len(shows) >= left && transcript.ProjectedBytes(msg) >= size {
			if left == 1 {
				break
			}
			return msg, nil, errCannotShorten
		}
	}
	return msg, shows, nil
}

func finishingWorkerJobID(entry OwedEntry, notice OwedNotice) string {
	if id := strings.TrimSpace(notice.WorkerJob); id != "" {
		return id
	}
	if entry.Kind == owedresults.KindWorkerResult || entry.Kind == owedresults.KindWorkerQuestion {
		return strings.TrimSpace(entry.SourceID)
	}
	return ""
}

func withoutSources(rows []OwedRow, sources map[owedresults.Kind][]string) []OwedRow {
	if len(sources) == 0 {
		return rows
	}
	kept := make([]OwedRow, 0, len(rows))
	for _, row := range rows {
		if !owedresults.Names(sources, row.Occurrence) {
			kept = append(kept, row)
		}
	}
	return kept
}
