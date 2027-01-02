// Package owedresults keeps the one durable fact that a session has not been
// shown a finished result. The transaction that settles a worker job or a scan
// opens a row; the transaction that writes the message showing it closes the
// row. The result itself stays in its own record.
package owedresults

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// Kind is what finished.
type Kind string

const (
	KindWorkerResult   Kind = "worker_result"
	KindWorkerQuestion Kind = "worker_question"
	KindScan           Kind = "scan"
	KindProcess        Kind = "process"
	// KindWatchFire is a fire of a query subscription, by its presentation id.
	// Its row says that the session was not told; the fire itself says whether
	// its rows were read.
	KindWatchFire Kind = "watch_fire"
)

// End names the end of one source of the kind, as a tool result states it.
func (k Kind) End(sourceID string) api.ShownEnd {
	return api.ShownEnd{Kind: string(k), SourceID: sourceID}
}

// Occurrence names one finish of one source. Attempt tells the finishes of a
// source that runs again apart; it is 0 for a scan.
type Occurrence struct {
	Kind     Kind
	SourceID string
	Attempt  int64
}

// Row is a result the session has not been shown.
type Row struct {
	Occurrence
	OpenedAt time.Time
	// StartsTurn is false for a command's end, for a row an upgrade or a rewind
	// left owed, and while the session is stopped.
	StartsTurn bool
	// WorkerID and Round name the round a worker's row settled. Both are zero
	// for a job that runs no worker round.
	WorkerID string
	Round    int64
	// Handle names the subscription of a watch fire.
	Handle string
	// OutcomeHandled reports that the host finished its own steps for the job.
	OutcomeHandled bool
	// Showable is false for a question while the turn that asked it still runs:
	// nobody can answer it yet.
	Showable bool
}

// Open lists what the session is owed, oldest first.
func Open(ctx context.Context, conn db.DBTX, sessionID string) ([]Row, error) {
	stored, err := db.New(conn).ListOpenOwedResults(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list owed results: %w", err)
	}
	rows := make([]Row, 0, len(stored))
	for _, row := range stored {
		openedAt, err := db.ParseTime(row.OpenedAt)
		if err != nil {
			return nil, fmt.Errorf("owed %s %s: %w", row.Kind, row.SourceID, err)
		}
		rows = append(rows, Row{
			Occurrence: Occurrence{Kind: Kind(row.Kind), SourceID: row.SourceID, Attempt: row.Attempt},
			OpenedAt:   openedAt, StartsTurn: row.StartsTurn != 0,
			WorkerID: row.WorkerID, Round: row.RoundOrdinal,
			Handle:         row.WatchHandle,
			OutcomeHandled: row.OutcomeHandled != 0, Showable: row.Showable != 0,
		})
	}
	return rows, nil
}

// SessionsToAsk lists the sessions with an open row that may start a turn.
func SessionsToAsk(ctx context.Context, conn db.DBTX) ([]string, error) {
	return db.New(conn).ListSessionsOwedTurn(ctx)
}

// SessionsOwedScan lists the sessions not yet shown the scan's result.
func SessionsOwedScan(ctx context.Context, conn db.DBTX, scanID string) ([]string, error) {
	return db.New(conn).ListSessionsOwedScan(ctx, scanID)
}

// JobRecorded reports whether the session was ever owed the job's result. It
// was not when its coordinator stopped the job.
func JobRecorded(ctx context.Context, conn db.DBTX, sessionID, workerJobID string) (bool, error) {
	recorded, err := db.New(conn).OwedJobRecorded(ctx, db.OwedJobRecordedParams{SessionID: sessionID, WorkerJobID: workerJobID})
	return recorded != 0, err
}

// ShownTx reports whether the finish the source had reached at the time was
// shown to the session, and names the message that showed it.
func ShownTx(ctx context.Context, tx *sql.Tx, sessionID string, kind Kind, sourceID string, at time.Time) (string, bool, error) {
	ref, err := db.New(tx).OwedResultRefAt(ctx, db.OwedResultRefAtParams{
		SessionID: sessionID, Kind: string(kind), SourceID: sourceID, At: timelayout.Format(at),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read owed %s %s: %w", kind, sourceID, err)
	}
	return ref.String, ref.Valid, nil
}

// OpenTx records that the session is owed the occurrence and that it may start a
// turn. An occurrence already recorded stays as it is.
func OpenTx(ctx context.Context, tx *sql.Tx, sessionID string, occurrence Occurrence, at time.Time) error {
	return openTx(ctx, tx, sessionID, occurrence, true, at)
}

// OpenProcessTx records that the session is owed the end of one attempt of a
// command, in the transaction that records the end. Recording the same end
// again changes nothing. It starts no turn: the next turn shows it.
func OpenProcessTx(ctx context.Context, tx *sql.Tx, sessionID, handle string, attempt int64, at time.Time) error {
	if attempt < 1 {
		return fmt.Errorf("owed command %s needs its attempt", handle)
	}
	return openTx(ctx, tx, sessionID, Occurrence{Kind: KindProcess, SourceID: handle, Attempt: attempt}, false, at)
}

// OpenWatchFireTx records that the session was not told of a fire, in the
// transaction that offers it. Without wakes the next turn tells it.
func OpenWatchFireTx(ctx context.Context, tx *sql.Tx, sessionID, presentationID string, wakes bool, at time.Time) error {
	return openTx(ctx, tx, sessionID, Occurrence{Kind: KindWatchFire, SourceID: presentationID}, wakes, at)
}

// SetWatchFiresWakeTx applies a subscription's new delivery to the fires the
// session was not told of.
func SetWatchFiresWakeTx(ctx context.Context, tx *sql.Tx, watchID string, wakes bool) error {
	arg := db.SetOwedWatchFiresWakeParams{WatchID: watchID}
	if wakes {
		arg.StartsTurn = 1
	}
	return db.New(tx).SetOwedWatchFiresWake(ctx, arg)
}

// WithdrawWatchFireTx drops the row of a fire that is taken back.
func WithdrawWatchFireTx(ctx context.Context, tx *sql.Tx, presentationID string) error {
	return db.New(tx).WithdrawOwedWatchFire(ctx, presentationID)
}

// WithdrawWatchTx drops the rows of every fire of a subscription.
func WithdrawWatchTx(ctx context.Context, tx *sql.Tx, watchID string) error {
	return db.New(tx).WithdrawOwedWatchFires(ctx, watchID)
}

func openTx(ctx context.Context, tx *sql.Tx, sessionID string, occurrence Occurrence, startsTurn bool, at time.Time) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("owed result needs a session")
	}
	row := db.OpenOwedResultParams{
		SessionID: sessionID, Kind: string(occurrence.Kind), SourceID: occurrence.SourceID,
		Attempt: occurrence.Attempt, OpenedAt: timelayout.Format(at),
	}
	if startsTurn {
		row.StartsTurn = 1
	}
	return db.New(tx).OpenOwedResult(ctx, row)
}

// OpenScanTx records that every session bound to the scan is owed its result.
func OpenScanTx(ctx context.Context, tx *sql.Tx, scanID string, at time.Time) error {
	return db.New(tx).OpenOwedScanResults(ctx, db.OpenOwedScanResultsParams{
		OpenedAt: timelayout.Format(at), ScanID: scanID,
	})
}

// CloseTx closes the occurrences in the transaction that shows them and returns
// those it closed. One missing from the return was shown elsewhere, so the
// caller must not show it.
func CloseTx(ctx context.Context, tx *sql.Tx, sessionID, ref string, occurrences []Occurrence) ([]Occurrence, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, fmt.Errorf("closing owed results needs the message that shows them")
	}
	var jobs []string
	for _, occurrence := range occurrences {
		if occurrence.Kind == KindProcess {
			jobs = append(jobs, occurrence.SourceID)
		}
	}
	// A told end of a job shows the fires in its output.
	if err := closeFiresTx(ctx, tx, sessionID, ref, nil, jobs); err != nil {
		return nil, err
	}
	return closeTx(ctx, tx, sessionID, ref, occurrences)
}

// closeFiresTx closes fires whose rows a message shows, and what the session is
// owed for them.
func closeFiresTx(ctx context.Context, tx *sql.Tx, sessionID, ref string, fires, jobs []string) error {
	closed, err := db.CloseShownFiresTx(ctx, tx, sessionID, ref, fires, jobs, time.Now().UTC())
	if err != nil {
		return err
	}
	told := make([]Occurrence, 0, len(closed))
	for _, id := range closed {
		told = append(told, Occurrence{Kind: KindWatchFire, SourceID: id})
	}
	_, err = closeTx(ctx, tx, sessionID, ref, told)
	return err
}

// closeTx is the one place that closes rows, and it settles what waited for them.
func closeTx(ctx context.Context, tx *sql.Tx, sessionID, ref string, occurrences []Occurrence) ([]Occurrence, error) {
	q := db.New(tx)
	closedAt := db.NullString(timelayout.Format(time.Now().UTC()))
	var closed []Occurrence
	for _, occurrence := range occurrences {
		rows, err := q.CloseOwedResult(ctx, db.CloseOwedResultParams{
			ClosedAt: closedAt, ClosedRef: db.NullString(ref),
			SessionID: sessionID, Kind: string(occurrence.Kind), SourceID: occurrence.SourceID, Attempt: occurrence.Attempt,
		})
		if err != nil {
			return nil, fmt.Errorf("close owed %s %s: %w", occurrence.Kind, occurrence.SourceID, err)
		}
		if rows != 1 {
			continue
		}
		closed = append(closed, occurrence)
		if occurrence.Kind != KindProcess {
			continue
		}
		if err := q.SettleShownCommandWatch(ctx, db.SettleShownCommandWatchParams{
			ShownBy: db.NullString(ref), SessionID: db.NullString(sessionID), Handle: db.NullString(occurrence.SourceID),
		}); err != nil {
			return nil, fmt.Errorf("settle the watch of command %s: %w", occurrence.SourceID, err)
		}
	}
	return closed, nil
}

// OpenResultTx owes the coordinator that started the job its result, in the
// transaction that records it.
func OpenResultTx(ctx context.Context, tx *sql.Tx, workerJobID string) error {
	parent, attempt, err := coordinatorOf(ctx, tx, workerJobID)
	if err != nil || parent == "" {
		return err
	}
	return db.New(tx).OpenOwedWorkerResult(ctx, db.OpenOwedWorkerResultParams{
		SessionID: parent, SourceID: workerJobID, Attempt: attempt, OpenedAt: timelayout.Format(time.Now().UTC()),
	})
}

// OpenQuestionTx owes the coordinator that started the job its question, in the
// transaction that stores the question.
func OpenQuestionTx(ctx context.Context, tx *sql.Tx, workerJobID string, at time.Time) error {
	parent, attempt, err := coordinatorOf(ctx, tx, workerJobID)
	if err != nil || parent == "" {
		return err
	}
	return db.New(tx).OpenOwedQuestion(ctx, db.OpenOwedQuestionParams{
		SessionID: parent, SourceID: workerJobID, Attempt: attempt, OpenedAt: timelayout.Format(at),
	})
}

func coordinatorOf(ctx context.Context, tx *sql.Tx, workerJobID string) (string, int64, error) {
	subject, err := db.New(tx).GetWorkerCompletionSubject(ctx, workerJobID)
	if err != nil {
		return "", 0, err
	}
	return strings.TrimSpace(subject.ParentSessionID), subject.Attempt, nil
}

// WithdrawQuestionTx drops the job's unshown question in the transaction that
// answers or clears it.
func WithdrawQuestionTx(ctx context.Context, tx *sql.Tx, workerJobID string) error {
	return db.New(tx).WithdrawOwedQuestion(ctx, workerJobID)
}

// Names reports whether sources, listed by kind, include the occurrence's.
func Names(sources map[Kind][]string, occurrence Occurrence) bool {
	return slices.Contains(sources[occurrence.Kind], occurrence.SourceID)
}

// CloseSourcesTx closes the open rows of the named sources, for a delivery that
// knows what finished but not which attempt. It returns what it closed.
func CloseSourcesTx(ctx context.Context, tx *sql.Tx, sessionID, ref string, sources map[Kind][]string) ([]Occurrence, error) {
	if err := closeFiresTx(ctx, tx, sessionID, ref, sources[KindWatchFire], sources[KindProcess]); err != nil {
		return nil, err
	}
	rows, err := Open(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	var shown []Occurrence
	for _, row := range rows {
		if Names(sources, row.Occurrence) {
			shown = append(shown, row.Occurrence)
		}
	}
	if len(shown) == 0 {
		return nil, nil
	}
	return CloseTx(ctx, tx, sessionID, ref, shown)
}

// CloseShownTx closes what a stored tool result shows, in the transaction that
// stores it.
func CloseShownTx(ctx context.Context, tx *sql.Tx, sessionID, messageID string, ends []api.ShownEnd) error {
	if len(ends) == 0 {
		return nil
	}
	_, err := CloseSourcesTx(ctx, tx, sessionID, messageID, Sources(ends))
	return err
}

// StillShown lists the ends that a result shows after what its text lost: a cut
// keeps the lasting ones, a refusal none. The session stays owed the others.
func StillShown(ends []api.ShownEnd, loss api.ResultLoss) []api.ShownEnd {
	switch loss {
	case api.ResultWhole:
		return ends
	case api.ResultCut:
		return slices.DeleteFunc(slices.Clone(ends), func(end api.ShownEnd) bool { return !end.Stays })
	default:
		return nil
	}
}

// Sources lists the sources of ends by kind.
func Sources(ends []api.ShownEnd) map[Kind][]string {
	if len(ends) == 0 {
		return nil
	}
	sources := map[Kind][]string{}
	for _, end := range ends {
		sources[Kind(end.Kind)] = append(sources[Kind(end.Kind)], end.SourceID)
	}
	return sources
}

// ErrUnread reports that every result and notice there is to show could not be read.
var ErrUnread = errors.New("what the session is owed could not be read")

// ErrSourceGone reports that the source of an owed result no longer exists, as
// opposed to one that could not be read.
var ErrSourceGone = errors.New("the source of an owed result no longer exists")

// CloseGone closes an open row whose source no longer exists.
func CloseGone(ctx context.Context, database db.Handle, sessionID string, occurrence Occurrence) error {
	return db.InTx(ctx, database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := closeTx(ctx, tx, sessionID, "", []Occurrence{occurrence})
		return err
	})
}

// ReopenForRewindTx drops every row (open or closed) whose work started at or
// after the rewind anchor, reopens remaining rows whose showing message is cut,
// lets the cleared checklist wait for none of them, and drops scan bindings
// created at or after the anchor so late finishes do not open new rows. It must
// run while the cut messages still exist. Reopened rows start no turn.
func ReopenForRewindTx(ctx context.Context, tx *sql.Tx, sessionID string, anchorOrd int64) error {
	q := db.New(tx)
	if err := q.DeleteOwedResultsCutByRewind(ctx, db.DeleteOwedResultsCutByRewindParams{
		SessionID: sessionID, AnchorOrd: anchorOrd,
	}); err != nil {
		return err
	}
	if err := q.ReopenOwedResultsForRewind(ctx, db.ReopenOwedResultsForRewindParams{
		SessionID: sessionID, AnchorOrd: anchorOrd,
	}); err != nil {
		return err
	}
	if err := q.ClearChecklistResults(ctx, sessionID); err != nil {
		return err
	}
	return q.DeleteSessionScanBindingsCutByRewind(ctx, db.DeleteSessionScanBindingsCutByRewindParams{
		SessionID: sessionID, AnchorOrd: anchorOrd,
	})
}
