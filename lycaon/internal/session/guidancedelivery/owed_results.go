package guidancedelivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/pkg/api"
)

// OwedNotice is what an opening says about one owed result.
type OwedNotice struct {
	Anchor   anchor.ID
	Envelope anchor.Envelope
	// Result and DecisionPending are the round's live state, for a worker.
	Result          map[string]any
	DecisionPending bool
	// Shown runs once the message is stored.
	Shown func()
}

// OwedPresenter describes an owed result from the source's own record.
type OwedPresenter func(ctx context.Context, sessionID string, row owedresults.Row) (OwedNotice, error)

// PresentOwed installs the presenter for a kind. A kind without one stays owed.
func (m *Service) PresentOwed(kind owedresults.Kind, present OwedPresenter) {
	if m.presenters == nil {
		m.presenters = map[owedresults.Kind]OwedPresenter{}
	}
	m.presenters[kind] = present
}

// SetOwedResults sets the database holding the owed rows.
func (m *Service) SetOwedResults(conn db.DBTX) { m.owed = conn }

// JobOwed reports whether the session was ever owed the job's result.
func (m *Service) JobOwed(ctx context.Context, sessionID, jobID string) (bool, error) {
	if m == nil || m.owed == nil {
		return false, nil
	}
	return owedresults.JobRecorded(ctx, m.owed, sessionID, jobID)
}

// OwedRows lists the session's open rows an opening can show.
func (m *Service) OwedRows(ctx context.Context, sessionID string) ([]owedresults.Row, error) {
	if m == nil || m.owed == nil {
		return nil, nil
	}
	rows, err := owedresults.Open(ctx, m.owed, sessionID)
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
	row     owedresults.Row
	covers  []owedresults.Occurrence
	earlier []int64
}

// owedEntries gives each worker one entry, for its latest round.
func owedEntries(rows []owedresults.Row) []owedEntry {
	entries := make([]owedEntry, 0, len(rows))
	byWorker := map[string]int{}
	for _, row := range rows {
		at, seen := byWorker[row.WorkerID]
		if row.WorkerID == "" || !seen {
			if row.WorkerID != "" {
				byWorker[row.WorkerID] = len(entries)
			}
			entries = append(entries, owedEntry{row: row, covers: []owedresults.Occurrence{row.Occurrence}})
			continue
		}
		entry := &entries[at]
		entry.covers = append(entry.covers, row.Occurrence)
		earlier := row.Round
		if row.Round >= entry.row.Round {
			earlier, entry.row = entry.row.Round, row
		}
		if earlier != entry.row.Round {
			entry.earlier = append(entry.earlier, earlier)
		}
	}
	return entries
}

var errShownElsewhere = errors.New("an owed result was shown by another message")

// deliverOwed records a message for every result the session is owed and closes
// the rows in the same transaction, except those the opening's own text shows.
func (m *Service) deliverOwed(ctx context.Context, sessionID string, shows map[owedresults.Kind][]string) error {
	for {
		rows, err := m.OwedRows(ctx, sessionID)
		if err != nil {
			return err
		}
		if rows = withoutSources(rows, shows); len(rows) == 0 {
			return nil
		}
		live, ok, err := m.renderContext(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("build owed result render context: %w", err)
		}
		if !ok {
			return nil
		}
		// A row another message closed is no longer listed, so each pass has
		// fewer rows left than the one before.
		if err := m.appendOwed(ctx, sessionID, owedEntries(rows), live); !errors.Is(err, errShownElsewhere) {
			return err
		}
	}
}

func (m *Service) appendOwed(ctx context.Context, sessionID string, entries []owedEntry, live kick.CoordinatorKickRenderContext) error {
	msgs := make([]api.Message, 0, len(entries))
	var shown []func()
	for _, entry := range entries {
		notice, err := m.presenters[entry.row.Kind](ctx, sessionID, entry.row)
		if err != nil {
			return fmt.Errorf("describe owed %s %s: %w", entry.row.Kind, entry.row.SourceID, err)
		}
		if len(entry.earlier) > 0 {
			vars := map[string]any{"earlier_rounds": entry.earlier}
			for key, value := range notice.Envelope.Vars {
				vars[key] = value
			}
			notice.Envelope.Vars = vars
		}
		view := live
		view.CompletedResult, view.DecisionPending = notice.Result, notice.DecisionPending
		text, err := m.anchors.Render(ctx, sessionID, notice.Anchor, notice.Envelope, view)
		if err != nil {
			return fmt.Errorf("render owed %s %s: %w", entry.row.Kind, entry.row.SourceID, err)
		}
		msgs = append(msgs, hostKickMessage(uuid.NewString(), notice.Anchor.String(), text, time.Now().UTC()))
		if notice.Shown != nil {
			shown = append(shown, notice.Shown)
		}
	}
	err := m.transcript.AppendWith(ctx, sessionID, func(tx *sql.Tx) error {
		for i, entry := range entries {
			closed, err := owedresults.CloseTx(ctx, tx, sessionID, owedresults.ClosedByOpening, msgs[i].ID, entry.covers)
			if err != nil {
				return err
			}
			if len(closed) != len(entry.covers) {
				return errShownElsewhere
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
	return nil
}

func withoutSources(rows []owedresults.Row, sources map[owedresults.Kind][]string) []owedresults.Row {
	if len(sources) == 0 {
		return rows
	}
	kept := make([]owedresults.Row, 0, len(rows))
	for _, row := range rows {
		if !owedresults.Names(sources, row.Occurrence) {
			kept = append(kept, row)
		}
	}
	return kept
}
