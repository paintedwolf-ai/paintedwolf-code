package app

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// scriptedCommand is a running background command that writes and ends when the
// test says so.
type scriptedCommand struct {
	handle string
	writes chan string
	exit   chan int
}

func (a *watchApp) startScripted(t *testing.T) scriptedCommand {
	t.Helper()
	c := scriptedCommand{writes: make(chan string), exit: make(chan int, 1)}
	handle, err := a.Sessions.Manager.Processes.Background.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: a.session.ID, RootSessionID: a.session.ID, ProjectID: a.session.ProjectID, CommandLine: "serve",
		Run: func(ctx context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			for {
				select {
				case text := <-c.writes:
					if _, err := io.WriteString(stdout, text); err != nil {
						return bgprocess.ProgramJobResult{ExitCode: 1}, err
					}
				case code := <-c.exit:
					return bgprocess.ProgramJobResult{ExitCode: code}, nil
				case <-ctx.Done():
					return bgprocess.ProgramJobResult{ExitCode: 1}, nil
				}
			}
		},
	})
	testutil.FailErr(t, "start the command", err)
	c.handle = handle
	return c
}

func (a *watchApp) resolvedReport(t *testing.T, lease string) string {
	t.Helper()
	var report string
	testutil.WaitFor(t, "the wait to end", func() bool {
		status, winner := a.lease(t, lease)
		report = winner.Report
		return status == "resolved"
	})
	return report
}

// A wait on a command's output or end finds what is there already, wakes for
// what comes later, and ends when the command can bring nothing more.
func TestWaitsFollowACommand(t *testing.T) {
	a := newWatchApp(t)
	c := a.startScripted(t)
	matches := func(pattern string) string {
		return `wait "SELECT text FROM output WHERE task_id = '` + c.handle + `' AND text LIKE '%` + pattern + `%'" && echo found || echo over`
	}

	later := a.parkedWait(t, matches("listening"))
	c.writes <- "starting\n"
	c.writes <- "listening on 8080\n"
	if report := a.resolvedReport(t, later); !strings.Contains(report, "listening on 8080") || !strings.Contains(report, `found\n`) {
		t.Fatalf("output that came during the wait: %s", report)
	}
	if out := a.run(t, matches("listening")); !strings.Contains(out, "listening on 8080") {
		t.Fatalf("output from before the wait: %s", out)
	}

	next := a.parkedWait(t, `wait --new "SELECT text FROM output WHERE task_id = '`+c.handle+`'"`)
	c.writes <- "second request\n"
	if report := a.resolvedReport(t, next); !strings.Contains(report, "second request") || strings.Contains(report, "listening") {
		t.Fatalf("a wait for new output: %s", report)
	}

	if out := a.run(t, `wait "SELECT id FROM process_details WHERE id = '`+c.handle+`' AND quiet_ms >= 20"`); !strings.Contains(out, c.handle) {
		t.Fatalf("a wait for silence: %s", out)
	}

	never := a.parkedWait(t, matches("absent"))
	c.exit <- 7
	if report := a.resolvedReport(t, never); !strings.Contains(report, "source_ended") || !strings.Contains(report, `over\n`) {
		t.Fatalf("a wait for output that cannot come any more: %s", report)
	}
	if out := a.run(t, `wait "SELECT exit_code FROM process_details WHERE id = '`+c.handle+`' AND ended_at IS NOT NULL"`); !strings.Contains(out, "7") {
		t.Fatalf("a wait for the end: %s", out)
	}
	if out := a.run(t, matches("absent")); !strings.Contains(out, "over") {
		t.Fatalf("a wait that begins after the end: %s", out)
	}
	if out := a.run(t, `wait --new "SELECT text FROM output WHERE task_id = '`+c.handle+`'"`); strings.Contains(out, "request") {
		t.Fatalf("a wait for new output at its end: %s", out)
	}
	for _, query := range []string{
		`SELECT 1 FROM output WHERE task_id = 'no-such-command'`,
		`SELECT 1 FROM process_details WHERE id = 'no-such-command' AND ended_at IS NOT NULL`,
	} {
		if status, _, raw := a.execute(t, `wait "`+query+`"`); status == 0 || !strings.Contains(raw, "no row with the ID") {
			t.Fatalf("%s: %s", query, raw)
		}
	}
}

const waitForAllWorkers = `wait "$db/records.db" "SELECT state, reason FROM requirements WHERE kind = 'workers_idle' AND state IN ('met', 'blocked')"`

const waitForNextResult = `wait "$db/records.db" "SELECT reason, subject FROM requirements WHERE kind = 'workers_idle' AND reason <> 'workers_running'"`

// A wait for workers ends when one of them cannot go on without its lead,
// before the wait or during it.
func TestAWaitForWorkersEndsWhenOneIsBlocked(t *testing.T) {
	const child, job = "blocked-child", "blocked-job"
	a := newWatchApp(t)
	a.seedWorking(t, child, job)
	during := a.parkedWait(t, waitForAllWorkers)
	_, err := a.Sessions.Decisions.Put(t.Context(), wire.WorkerDecisionRequest{ChildSessionID: child, WorkerID: job, Question: "Which one?", Options: []string{"one", "two"}})
	testutil.FailErr(t, "ask for a decision", err)
	for when, out := range map[string]string{
		"during the wait": a.resolvedReport(t, during), "before the wait": a.run(t, waitForAllWorkers), "before a wait for the next result": a.run(t, waitForNextResult),
	} {
		if !strings.Contains(out, "decision_pending") {
			t.Fatalf("a question %s: %s", when, out)
		}
	}
}

// Each way in which agents waited and read output is one command.
func TestEachUsualWaitIsOneCommand(t *testing.T) {
	a := newWatchApp(t)
	a.seedWorking(t, "first-child", "first-job")
	a.seedWorking(t, "second-child", "second-job")
	const finished = `SELECT id FROM tasks WHERE kind = 'worker' AND state = 'done'`

	named := a.parkedWait(t, `timeout 600 wait "$db/records.db" "`+finished+` AND id = 'second-job'"`)
	a.finishWorker(t, "second-job")
	if report := a.resolvedReport(t, named); !strings.Contains(report, "second-job") {
		t.Fatalf("a wait for one worker: %s", report)
	}
	if out := a.run(t, `timeout 600 `+waitForNextResult); !strings.Contains(out, "second-job") || strings.Contains(out, "first-job") {
		t.Fatalf("a wait for the next worker, when one has finished: %s", out)
	}
	expires := a.parkedWait(t, `timeout 0.2 `+waitForAllWorkers+`; echo "ended $?"`)
	if report := a.resolvedReport(t, expires); !strings.Contains(report, "ended 124") {
		t.Fatalf("a wait that reaches its limit: %s", report)
	}
	all := a.parkedWait(t, `timeout 600 `+waitForAllWorkers+` && echo all idle`)
	a.finishWorker(t, "first-job")
	if report := a.resolvedReport(t, all); !strings.Contains(report, "all idle") {
		t.Fatalf("a wait for all workers: %s", report)
	}

	c := a.startScripted(t)
	ended := a.parkedWait(t, `timeout 600 wait `+c.handle+`; echo "ended $?"`)
	c.writes <- "one\n"
	c.writes <- "two\n"
	c.exit <- 3
	if report := a.resolvedReport(t, ended); !strings.Contains(report, "ended 3") {
		t.Fatalf("a wait for a job: %s", report)
	}
	read := func(from string) string {
		return a.run(t, `sqlite3 -readonly "$db/records.db" "SELECT text FROM output WHERE task_id = '`+c.handle+`' AND end_offset > `+from+` ORDER BY seq"`)
	}
	if all, rest := read("0"), read("4"); !strings.Contains(all, "one") || !strings.Contains(all, "two") || strings.Contains(rest, "one") || !strings.Contains(rest, "two") {
		t.Fatalf("output from the start: %q, and from an offset: %q", all, rest)
	}
}
