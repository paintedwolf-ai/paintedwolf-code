package guidancedelivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// OwedNotice is what an opening says about one owed result.
type OwedNotice struct {
	Anchor   anchor.ID
	Envelope anchor.Envelope
	// WorkerJob, Result, Worker and DecisionPending are the round's live state.
	WorkerJob       string
	Result          map[string]any
	Worker          *kick.WorkerObservation
	DecisionPending bool
	// ActionGroup names what the notice asks for. An opening asks once for all
	// its notices of a group; one without a group always asks.
	ActionGroup string
	// Shown runs once the message is stored.
	Shown func()
}

// OwedEntry is one open row an opening describes.
type OwedEntry struct {
	owedresults.Row
	// Standing was read with the row; empty for a row that is no worker result.
	Standing workerstate.ResultStanding
	// EarlierRounds are the worker's rounds the same notice accounts for.
	EarlierRounds []int
}

// OwedPresenter describes an owed result from the source's own record.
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
func (m *Service) CloseGone(ctx context.Context, sessionID string, row owedresults.Row) error {
	slog.WarnContext(ctx, "an owed result has lost its source", "session_id", sessionID, "kind", row.Kind, "source_id", row.SourceID)
	return owedresults.CloseGone(ctx, m.owed, sessionID, row.Occurrence)
}

func (m *Service) owedRows(ctx context.Context, conn db.DBTX, sessionID string) ([]owedresults.Row, error) {
	rows, err := owedresults.Open(ctx, conn, sessionID)
	if err != nil {
		return nil, err
	}
	shown := rows[:0]
	for _, row := range rows {
		if m.presenters[row.Kind] != nil {
			shown = append(shown, row)
		}
	}
	return shown, nil
}

// owedEntry is one message of an opening: the row it describes and every row
// it accounts for.
type owedEntry struct {
	OwedEntry
	covers []owedresults.Occurrence
}

// owedEntries gives each worker one entry, for its latest readable round.
func owedEntries(rows []OwedRow) []owedEntry {
	entries := make([]owedEntry, 0, len(rows))
	byWorker := map[string]int{}
	for _, row := range rows {
		at, seen := byWorker[row.WorkerID]
		if row.WorkerID == "" || !seen {
			if row.WorkerID != "" {
				byWorker[row.WorkerID] = len(entries)
			}
			entry := owedEntry{OwedEntry: OwedEntry{Row: row.Row}, covers: []owedresults.Occurrence{row.Occurrence}}
			if row.Kind == owedresults.KindWorkerResult {
				entry.Standing = row.StandingState.Standing
			}
			entries = append(entries, entry)
			continue
		}
		entry := &entries[at]
		entry.covers = append(entry.covers, row.Occurrence)
		earlier := row.Round
		if row.Round >= entry.Round {
			earlier, entry.Row = entry.Round, row.Row
			if row.Kind == owedresults.KindWorkerResult {
				entry.Standing = row.StandingState.Standing
			}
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
func (m *Service) deliverOwed(ctx context.Context, sessionID string, shows map[owedresults.Kind][]string) error {
	for {
		rows, err := m.OwedStandings(ctx, sessionID)
		if err != nil {
			return err
		}
		rows = withoutOwedSources(rows, shows)
		if len(rows) == 0 {
			return nil
		}
		readable := make([]OwedRow, 0, len(rows))
		var unread error
		for _, row := range rows {
			if row.Kind == owedresults.KindWorkerResult {
				switch row.StandingState.Kind {
				case workeroutcomes.StandingGone:
					if err := m.CloseGone(ctx, sessionID, row.Row); err != nil {
						return err
					}
					continue
				case workeroutcomes.StandingUnreadable:
					unread = errors.Join(unread, row.StandingState.Err)
					continue
				case workeroutcomes.StandingKnown, workeroutcomes.StandingRunning:
				}
			}
			readable = append(readable, row)
		}
		if len(readable) == 0 {
			return unread
		}
		live, ok, err := m.renderContext(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("build owed result render context: %w", err)
		}
		if !ok {
			return unread
		}
		// A closed row is no longer listed, so each pass has fewer rows left than
		// the one before.
		if err := m.appendOwed(ctx, sessionID, owedEntries(readable), live); !errors.Is(err, errRowsChanged) {
			return errors.Join(unread, err)
		}
	}
}

// appendOwed records the messages of the entries. A result that could not be
// read stays owed and is reported once the others are recorded.
func (m *Service) appendOwed(ctx context.Context, sessionID string, entries []owedEntry, live kick.CoordinatorKickRenderContext) error {
	msgs := make([]api.Message, 0, len(entries))
	described := make([]owedEntry, 0, len(entries))
	var shown []func()
	var unread error
	asked := map[string]bool{}
	for _, entry := range entries {
		notice, err := m.presenters[entry.Kind](ctx, sessionID, entry.OwedEntry)
		if errors.Is(err, owedresults.ErrSourceGone) {
			if err := m.CloseGone(ctx, sessionID, entry.Row); err != nil {
				return err
			}
			// The entry may cover rows whose sources are still there.
			return errRowsChanged
		}
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("describe owed %s %s: %w", entry.Kind, entry.SourceID, err))
			continue
		}
		view := live
		view.CompletedResult, view.DecisionPending, view.ObservedWorker = notice.Result, notice.DecisionPending, notice.Worker
		view.SuppressGroupAction = asked[notice.ActionGroup]
		asked[notice.ActionGroup] = notice.ActionGroup != ""
		rendered, err := m.anchors.Render(ctx, sessionID, notice.Anchor, notice.Envelope, view)
		if err != nil {
			return fmt.Errorf("render owed %s %s: %w", entry.Kind, entry.SourceID, err)
		}
		msg := hostKickMessage(uuid.NewString(), notice.Anchor.String(), rendered.Text, rendered.Parts, time.Now().UTC())
		msg.WorkerID = notice.WorkerJob
		msgs, described = append(msgs, msg), append(described, entry)
		if notice.Shown != nil {
			shown = append(shown, notice.Shown)
		}
	}
	if len(described) == 0 {
		return unread
	}
	err := m.transcript.AppendWith(ctx, sessionID, func(tx *sql.Tx) error {
		for i, entry := range described {
			closed, err := owedresults.CloseTx(ctx, tx, sessionID, owedresults.ClosedByOpening, msgs[i].ID, entry.covers)
			if err != nil {
				return err
			}
			if len(closed) != len(entry.covers) {
				return errRowsChanged
			}
		}
		return nil
	}, msgs...)
	if err != nil {
		return err
	}
	for _, done := range shown {
		done()
	}
	return unread
}

func withoutOwedSources(rows []OwedRow, sources map[owedresults.Kind][]string) []OwedRow {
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
