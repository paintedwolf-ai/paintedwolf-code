package promptcache

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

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
	jobs, err := h.Workers.Tasks.ListBySession(ctx, project, parent)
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

// checkFanoutShown checks that a message of the parent showed each finished job
// and that the parent is owed nothing.
func checkFanoutShown(t *testing.T, ctx context.Context, handle db.Handle, parent string, count int) {
	t.Helper()
	var finished, shown, open int
	testutil.FailErr(t, "read what the parent was shown", handle.QueryRowContext(ctx, `
SELECT (SELECT count(*) FROM worker_jobs WHERE parent_session_id = ?1 AND status = 'complete'),
       (SELECT count(DISTINCT owed.source_id) FROM owed_results owed
        JOIN worker_jobs job ON job.id = owed.source_id AND job.parent_session_id = ?1
        JOIN messages told ON told.id = owed.closed_ref AND told.session_id = ?1
        WHERE owed.session_id = ?1 AND owed.kind = 'worker_result'),
       (SELECT count(*) FROM owed_results WHERE session_id = ?1 AND closed_at IS NULL)`, parent).Scan(&finished, &shown, &open))
	if count < 1 || finished != count || shown != count || open != 0 {
		t.Fatalf("parent was shown %d of %d finished jobs and is owed %d, want %d shown", shown, finished, open, count)
	}
}
