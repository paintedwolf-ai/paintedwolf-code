package promptcache

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type presentationMismatch struct {
	committed, rows, valid, expected int
}

func (m presentationMismatch) Error() string {
	return fmt.Sprintf("terminal result coverage: %d committed, %d presentations, %d with valid ownership, expected %d", m.committed, m.rows, m.valid, m.expected)
}

// Derive the obligations from committed jobs, independently of acknowledgements.
func verifyFanoutPresentations(ctx context.Context, handle db.DBTX, parent string, want int) error {
	var complete, owned, valid int
	err := handle.QueryRowContext(ctx, `
 WITH expected AS (
 SELECT r.id
 FROM worker_jobs j
 JOIN worker_results r ON r.worker_job_id=j.id AND r.status='complete'
 JOIN worker_attempts a ON a.id=r.worker_attempt_id AND a.worker_job_id=j.id AND a.status='succeeded'
 WHERE j.parent_session_id=?1 AND j.status='complete'
 ), facts AS (
 SELECT p.result_id, o.session_id, e.id,
   (n.result_id=e.id AND m.session_id=?1 AND p.lease_id='' AND p.summary_id='') OR
   (l.session_id=?1 AND l.resume_delivered_at IS NOT NULL AND json_extract(l.winner_json,'$.kind')=?2
    AND s.turn_id=a.turn_id AND p.notice_id='' AND p.summary_id='') OR
   (sm.session_id=?1 AND json_extract(sm.worker_summary_json,'$.result_handle')=e.id
    AND p.notice_id='' AND p.lease_id='') AS route_valid
 FROM worker_result_presentations p
 LEFT JOIN expected e ON e.id=p.result_id
 JOIN model_outputs o ON o.id=p.output_id
 JOIN turn_attempts a ON a.id=o.turn_attempt_id
 LEFT JOIN worker_result_notices n ON n.message_id=p.notice_id
 LEFT JOIN messages m ON m.id=n.message_id
 LEFT JOIN wait_leases l ON l.id=p.lease_id
 LEFT JOIN turn_submissions s ON s.submission_id=l.id
 LEFT JOIN messages sm ON sm.id=p.summary_id
 WHERE o.session_id=?1 OR e.id IS NOT NULL
 )
 SELECT (SELECT count(*) FROM expected),count(*),
 count(DISTINCT CASE WHEN route_valid AND session_id=?1 THEN id END) FROM facts`, parent, await.AllWorkersIdle).Scan(&complete, &owned, &valid)
	if err != nil {
		return err
	}
	if want < 1 || complete != want || owned != complete || valid != complete {
		return presentationMismatch{committed: complete, rows: owned, valid: valid, expected: want}
	}
	return nil
}

type fanoutRead struct {
	session string
	path    string
}

// Match wire briefs to completed jobs through the child that read the file.
func verifyFanoutCompletions(t *testing.T, ctx context.Context, h *wiring.Harness, project, parent string, briefs map[string]fanoutRead, expected map[string]string) (int, int) {
	t.Helper()
	if len(expected) == 0 || len(briefs) != len(expected) {
		t.Fatalf("observed %d worker briefs, expected %d", len(briefs), len(expected))
	}
	paths := make(map[string]string, len(expected))
	for id := range expected {
		read := briefs[id]
		if read.session == "" || read.path == "" || paths[read.session] != "" {
			t.Fatalf("missing or reused child for brief %q: %+v", id, read)
		}
		paths[read.session] = read.path
	}
	jobs, err := h.Workers.Queue.ListBySession(ctx, project, parent)
	testutil.FailErr(t, "list fanout jobs", err)
	if len(jobs) != len(paths) {
		t.Fatalf("found %d jobs for %d observed children", len(jobs), len(paths))
	}
	reads := 0
	for _, job := range jobs {
		path, found := paths[job.ChildSessionID]
		if job.Status != api.WorkerStatusComplete || !found {
			t.Fatalf("unexpected job %q in state %q for child %q", job.ID, job.Status, job.ChildSessionID)
		}
		delete(paths, job.ChildSessionID)
		msgs, err := h.Store.Transcript.GetMessages(ctx, job.ChildSessionID)
		testutil.FailErr(t, "read fanout child transcript", err)
		reads += verifyCompletedCommandReadSequence(t, job.ID, msgs, []string{path})
	}
	return len(jobs), reads
}

// Shadow the durable rows on a single connection so a duplicate can be observed
// without weakening the store's unique result key.
func checkFanoutPresentations(t *testing.T, ctx context.Context, handle db.Handle, parent string, count int) {
	t.Helper()
	testutil.FailErr(t, "committed presentations", verifyFanoutPresentations(ctx, handle, parent, count))
	tx, err := handle.BeginTx(ctx, nil)
	testutil.FailErr(t, "open presentation controls", err)
	defer func() { _ = tx.Rollback() }()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.ExecContext(ctx, query, args...)
		testutil.FailErr(t, "stage presentation control", err)
	}
	const recorded = "SELECT result_id, output_id, notice_id, lease_id, summary_id FROM main.worker_result_presentations"
	exec("CREATE TEMP TABLE worker_result_presentations AS " + recorded)
	exec("CREATE TEMP TABLE model_outputs AS SELECT id, session_id, turn_attempt_id FROM main.model_outputs")
	var first, second, child string
	err = tx.QueryRowContext(ctx, `
SELECT min(p.result_id), max(p.result_id), min(j.child_session_id)
FROM worker_result_presentations p
JOIN worker_results r ON r.id = p.result_id
JOIN worker_jobs j ON j.id = r.worker_job_id
WHERE j.parent_session_id = ?`, parent).Scan(&first, &second, &child)
	testutil.FailErr(t, "select observed sibling results", err)
	if first == "" || first == second || child == "" || child == parent {
		t.Fatal("presentation controls require distinct results and an independent child")
	}
	check := func(name string, rows, valid int) {
		t.Helper()
		want := presentationMismatch{committed: count, rows: rows, valid: valid, expected: count}
		var got presentationMismatch
		if err := verifyFanoutPresentations(ctx, tx, parent, count); !errors.As(err, &got) || got != want {
			t.Fatalf("%s: got %v, want %v", name, err, want)
		}
		t.Logf("rejected %s: %v", name, want)
	}
	reset := func() {
		t.Helper()
		exec("DELETE FROM temp.worker_result_presentations")
		exec("INSERT INTO temp.worker_result_presentations " + recorded)
		testutil.FailErr(t, "unaltered presentation controls", verifyFanoutPresentations(ctx, tx, parent, count))
	}
	testutil.FailErr(t, "unmodified presentation snapshot", verifyFanoutPresentations(ctx, tx, parent, count))
	exec("DELETE FROM temp.worker_result_presentations WHERE result_id = ?", first)
	check("missing presentation", count-1, count-1)
	reset()
	exec("INSERT INTO temp.worker_result_presentations "+recorded+" WHERE result_id = ?", second)
	check("duplicate presentation", count+1, count)
	exec("DELETE FROM temp.worker_result_presentations WHERE result_id = ?", first)
	check("balanced substitution", count, count-1)
	reset()
	exec("UPDATE temp.model_outputs SET session_id = ? WHERE session_id = ?", child, parent)
	check("wrong output owner", count, 0)
	testutil.FailErr(t, "discard presentation controls", tx.Rollback())
	testutil.FailErr(t, "retained presentations", verifyFanoutPresentations(ctx, handle, parent, count))
}
