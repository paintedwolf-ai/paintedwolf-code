package app

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// A watch on finished scans knows how far the log reaches whether or not its
// session may read about workers. A withheld kind is then neither an outage nor
// a loss, and a lost event is still found.
func TestWithheldKindsNeitherHideNorInventALoss(t *testing.T) {
	const examinedScans, scans = 2, 4
	withoutWorkers := slices.DeleteFunc(recordrelations.Kinds(), func(kind recordrelations.Kind) bool {
		return kind == recordrelations.CoordinationKind
	})
	for withheld, atStart := range map[string]struct{ first, then []recordrelations.Kind }{
		"never":          {recordrelations.Kinds(), recordrelations.Kinds()},
		"from the start": {withoutWorkers, withoutWorkers},
		"meanwhile":      {recordrelations.Kinds(), withoutWorkers},
		"at first":       {withoutWorkers, recordrelations.Kinds()},
	} {
		for _, lost := range []struct {
			name string
			// examined is how many scans were examined, dropped how many are gone.
			examined, dropped int
		}{
			{"the last examined is kept", examinedScans, 0},
			{"the one before it is gone", examinedScans, examinedScans - 1},
			{"it is gone", examinedScans, examinedScans},
			{"the next one is gone", examinedScans, examinedScans + 1},
			{"it is the newest", scans, 0},
			{"the newest is gone", scans, scans},
			{"all are gone before the look", examinedScans, scans},
		} {
			t.Run(withheld+"/"+lost.name, func(t *testing.T) {
				f := newEventsFixture(t, noReaders)
				f.tools.Host.BindRecordReadersForReach = newQuestionReadersBinder(f.store)
				ctx, session := t.Context(), f.route.SessionID
				testdbseed.InsertWorkerJob(t, f.store, "job-1", "worker-1")
				_, err := f.store.ExecContext(ctx, `UPDATE worker_jobs SET parent_session_id = ? WHERE id = 'job-1'`, session)
				testutil.FailErr(t, "own the worker", err)

				tx, err := f.store.BeginTx(ctx, nil)
				testutil.FailErr(t, "begin", err)
				defer func() { _ = tx.Rollback() }()
				lastOfScan := make([]int64, scans+1)
				for i := 1; i <= scans; i++ {
					scan := fmt.Sprintf("scan-%d", i)
					_, err = tx.ExecContext(ctx, `
						INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
						VALUES (?1, '/tmp/s', '["security"]', 'complete', '2026-12-24T00:00:00Z', ?1)`, scan)
					testutil.FailErr(t, "seed scan", err)
					_, err = tx.ExecContext(ctx, `INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, ?, '2026-12-24T00:00:00Z')`, session, scan)
					testutil.FailErr(t, "bind scan", err)
					testutil.FailErr(t, "tell of a worker", questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{Kind: "notice", TaskID: "job-1", SourceRecordID: scan}))
					testutil.FailErr(t, "finish scan", questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{Kind: "scan_finished", TaskID: scan, SourceRecordID: scan, TaskOutcome: "succeeded"}))
					testutil.FailErr(t, "last event", tx.QueryRowContext(ctx, `SELECT MAX(global_seq) FROM event_log`).Scan(&lastOfScan[i]))
				}
				testutil.FailErr(t, "commit", tx.Commit())

				req := f.request("$db/records.db", "SELECT seq, epoch, task_id FROM events WHERE kind = 'scan_finished'")
				req.Mode = sqlshape.ModeOccurrence
				look := func(sub *queryengine.Subscription, kinds []recordrelations.Kind) queryengine.EvalSnapshot {
					t.Helper()
					f.boundary = boundaryReading(kinds...)
					snap, err := f.evaluator.Evaluate(ctx, f.route, sub)
					testutil.FailErr(t, "look", err)
					if !snap.Complete {
						t.Fatalf("the finished scans are incomplete: %s", snap.IncompleteReason)
					}
					return snap
				}
				f.boundary = boundaryReading(atStart.first...)
				sub := f.subscription(t, req)
				before := look(sub, atStart.first)
				if len(before.Rows) != scans || before.OldestRetainedSeq != 1 {
					t.Fatalf("before the loss: %+v", before)
				}
				sub.Occurrences.Epoch, sub.Occurrences.ExaminedThrough = before.OccurrenceEpoch, before.Rows[lost.examined-1].OccurrenceSeq
				_, err = f.store.ExecContext(ctx, `DELETE FROM event_log WHERE global_seq <= ?`, lastOfScan[lost.dropped])
				testutil.FailErr(t, "drop events", err)

				after := look(sub, atStart.then)
				// Another view has numbers of its own, and is read from its beginning.
				anew := after.OccurrenceEpoch != sub.Occurrences.Epoch
				if anew && slices.Equal(atStart.first, atStart.then) {
					t.Fatalf("the same rights changed the epoch from %q to %q", sub.Occurrences.Epoch, after.OccurrenceEpoch)
				}
				examined := lost.examined
				if anew {
					examined = 0
				}
				if got, want := len(after.Rows), scans-max(examined, lost.dropped); got != want {
					t.Errorf("%d scans are new, want %d: %+v", got, want, after)
				}
				from := sub.Occurrences.ExaminedThrough
				if anew {
					from = 0
				}
				if missing := after.OldestRetainedSeq > from+1; missing != (lost.dropped > examined) {
					t.Errorf("a loss is found: %t; the log reaches from %d to %d, examined to %d", missing, after.OldestRetainedSeq, after.LatestOccurrenceSeq, from)
				}
			})
		}
	}
}
