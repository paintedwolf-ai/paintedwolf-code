package processrelations

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fixture struct {
	jobs     *bgprocess.Registry
	database interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}
}

func newFixture(t *testing.T, config bgprocess.Config) fixture {
	t.Helper()
	database := testdbfixture.Open(t, "process-relations.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "other", testdbseed.DefaultProjectID)
	runs := processruns.New(database, "boot-1", func(_ context.Context, start processruns.Start) string { return start.Command })
	jobs := bgprocess.NewRegistry(config, bgprocess.Hooks{Runs: runs})
	jobs.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { testutil.FailErr(t, "close jobs", jobs.Lifecycle.Close(context.WithoutCancel(t.Context()))) })
	return fixture{jobs: jobs, database: database}
}

func (f fixture) readers(session string) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	inTx := func(ctx context.Context, read func(*sql.Tx) error) error {
		tx, err := f.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		return read(tx)
	}
	Bind(readers, Source{SessionID: session, Jobs: f.jobs, Statement: inTx, Latest: inTx})
	return readers
}

func (f fixture) run(t *testing.T, writes ...string) string {
	t.Helper()
	handle, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "make", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			for _, text := range writes {
				if _, err := io.WriteString(stdout, text); err != nil {
					return bgprocess.ProgramJobResult{ExitCode: 1}, err
				}
			}
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start program", err)
	_, _, err = f.jobs.Lifecycle.Wait(t.Context(), "session", handle)
	testutil.FailErr(t, "wait", err)
	return handle
}

func lost(gaps []recordrelations.Incomplete, task string) int64 {
	for _, gap := range gaps {
		if gap.Reason == recordrelations.ReasonUnrecordedHistory && gap.Subject == task {
			return gap.Count
		}
	}
	return 0
}

// From every offset, a read reports a loss exactly when bytes it asked for are
// gone, so an agent that pages past a loss reads completely again.
func TestOutputReportsALossOnlyToReadsThatAskedForIt(t *testing.T) {
	config := bgprocess.DefaultConfig()
	config.RingBufferBytes = 64
	f := newFixture(t, config)
	var writes []string
	for i := range 20 {
		writes = append(writes, fmt.Sprintf("line %03d\n", i))
	}
	written := strings.Join(writes, "")
	task := f.run(t, writes...)
	read := f.readers("session").Output

	rows, gaps, err := read(t.Context(), recordrelations.Request{Equal: map[string]any{"task_id": task}})
	testutil.FailErr(t, "read output", err)
	if len(rows) == 0 || rows[0].Offset == 0 {
		t.Fatalf("rows = %+v, want a retained tail", rows)
	}
	head := rows[0].Offset
	if lost(gaps, task) != head {
		t.Fatalf("gaps = %+v, want %d bytes lost", gaps, head)
	}
	for _, column := range []string{"end_offset", "offset"} {
		for after := range int64(len(written)) {
			_, gaps, err := read(t.Context(), recordrelations.Request{Equal: map[string]any{"task_id": task}, Above: map[string]int64{column: after}})
			testutil.FailErr(t, "page output", err)
			// The first byte a read asks for follows the bound.
			from := after
			if column == "offset" {
				from++
			}
			if want := max(head-from, 0); lost(gaps, task) != want {
				t.Fatalf("%s > %d: gaps = %+v, want %d bytes lost before %d", column, after, gaps, want, head)
			}
		}
	}
	for _, row := range rows {
		if row.Text != written[row.Offset:row.EndOffset] {
			t.Fatalf("row %+v does not hold its own bytes", row)
		}
	}
	_, gaps, err = read(t.Context(), recordrelations.Request{Equal: map[string]any{"epoch": "an earlier start"}})
	if err != nil || lost(gaps, "an earlier start") == 0 {
		t.Fatalf("another epoch: gaps = %+v, err = %v", gaps, err)
	}
}

// Every relation of a retained job is complete, one the host let go is a
// reported loss, and another session reads neither. An end that the database
// refused to record changes none of it.
func TestRetainedJobsAreCompleteAndForgottenOnesAreReported(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(fmt.Sprintf("recorded=%t", recorded), func(t *testing.T) { readRetainedAndForgotten(t, recorded) })
	}
}

func readRetainedAndForgotten(t *testing.T, recorded bool) {
	t.Helper()
	config := bgprocess.DefaultConfig()
	config.MaxRecent = 1
	f := newFixture(t, config)
	if !recorded {
		tx, err := f.database.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin", err)
		_, err = tx.ExecContext(t.Context(), `CREATE TRIGGER refuse_ends BEFORE UPDATE OF phase ON process_runs
			WHEN NEW.phase = 'ended' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		testutil.FailErr(t, "refuse ends", err)
		testutil.FailErr(t, "commit", tx.Commit())
	}
	forgotten := f.run(t, "one\n")
	kept := f.run(t, "two\n")
	type result struct {
		tasks []string
		gaps  []recordrelations.Incomplete
		err   error
	}
	relations := func(readers *recordrelations.Readers) map[string]func(recordrelations.Request) result {
		return map[string]func(recordrelations.Request) result{
			"output": func(req recordrelations.Request) (r result) {
				rows, gaps, err := readers.Output(t.Context(), req)
				for _, row := range rows {
					r.tasks = append(r.tasks, row.TaskId)
				}
				r.gaps, r.err = gaps, err
				return r
			},
			"network": func(req recordrelations.Request) (r result) {
				_, r.gaps, r.err = readers.Network(t.Context(), req)
				return r
			},
			"confinement": func(req recordrelations.Request) (r result) {
				rows, gaps, err := readers.Confinement(t.Context(), req)
				for _, row := range rows {
					r.tasks = append(r.tasks, row.TaskId)
				}
				r.gaps, r.err = gaps, err
				return r
			},
			"sandbox_refusals": func(req recordrelations.Request) (r result) {
				_, r.gaps, r.err = readers.SandboxRefusals(t.Context(), req)
				return r
			},
		}
	}
	for name, read := range relations(f.readers("session")) {
		for _, tc := range []struct {
			task    string
			missing bool
		}{{"", true}, {forgotten, true}, {kept, false}} {
			req := recordrelations.Request{Equal: map[string]any{}}
			if tc.task != "" {
				req.Equal["task_id"] = tc.task
			}
			got := read(req)
			testutil.FailErr(t, name, got.err)
			if (len(got.gaps) > 0) != tc.missing || slices.Contains(got.tasks, forgotten) {
				t.Fatalf("%s of %q = %+v, want missing %v", name, tc.task, got, tc.missing)
			}
		}
	}
	for name, read := range relations(f.readers("other")) {
		if got := read(recordrelations.Request{}); got.err != nil || len(got.tasks)+len(got.gaps) > 0 {
			t.Fatalf("%s from another session = %+v", name, got)
		}
	}
	details, _, err := f.readers("session").ProcessDetails(t.Context(), recordrelations.Request{})
	if err != nil || len(details) != 2 {
		t.Fatalf("details = %+v, err = %v, want both runs", details, err)
	}
	for _, detail := range details {
		if detail.EndedAt == nil || detail.ExitCode == nil || *detail.ExitCode != 0 {
			t.Fatalf("ended command reads as unfinished: %+v", detail)
		}
	}
	others, _, err := f.readers("other").ProcessDetails(t.Context(), recordrelations.Request{})
	if err != nil || len(others) != 0 {
		t.Fatalf("another session's details = %+v, err = %v", others, err)
	}
}

// Each fact the boundary report states changes the row built from it.
func TestEveryBoundaryFactReachesItsRow(t *testing.T) {
	base := bgprocess.TaskConfinement{TaskID: "task"}
	for name, set := range map[string]func(*bgprocess.TaskConfinement){
		"confined":         func(c *bgprocess.TaskConfinement) { c.Report.Confined = true },
		"process control":  func(c *bgprocess.TaskConfinement) { c.Report.ProcessControl = true },
		"credential store": func(c *bgprocess.TaskConfinement) { c.Report.CredentialStore = true },
		"host execution":   func(c *bgprocess.TaskConfinement) { c.Report.HostExecution = true },
		"network mode":     func(c *bgprocess.TaskConfinement) { c.Report.NetworkMode = "blocked" },
		"proxy":            func(c *bgprocess.TaskConfinement) { c.Report.SocksProxy = true },
		"posture":          func(c *bgprocess.TaskConfinement) { c.Report.NetworkPosture = "open" },
		"refusal":          func(c *bgprocess.TaskConfinement) { c.Report.BoundaryRefusal = "subject" },
		"listen":           func(c *bgprocess.TaskConfinement) { c.Report.ListenGranted = true },
		"listen ports":     func(c *bgprocess.TaskConfinement) { c.Report.ListenPorts = []uint16{80} },
		"loopback":         func(c *bgprocess.TaskConfinement) { c.Report.LoopbackGranted = true },
		"loopback ports":   func(c *bgprocess.TaskConfinement) { c.Report.LoopbackPorts = []uint16{80} },
		"omitted refusals": func(c *bgprocess.TaskConfinement) { c.Report.SandboxRefusalsOmitted = 1 },
		"witness":          func(c *bgprocess.TaskConfinement) { c.Report.SandboxRefusalWitness = confine.WitnessKernel },
		"settled":          func(c *bgprocess.TaskConfinement) { c.SettledProcesses = 1 },
		"downloaded code": func(c *bgprocess.TaskConfinement) {
			c.Report.RemotePackageExecution = &confine.RemotePackageExecutionBoundary{Environment: "fixed"}
		},
	} {
		changed := base
		set(&changed)
		if confinementRow(changed)[0] == confinementRow(base)[0] {
			t.Errorf("%s does not reach the confinement row", name)
		}
	}
}

// Silence is measured on the clock that dates the writes.
func TestQuietFollowsTheWriteClock(t *testing.T) {
	config := bgprocess.DefaultConfig()
	now := time.Minute
	config.Mono = func() time.Duration { return now }
	f := newFixture(t, config)
	ready, release := make(chan struct{}), make(chan struct{})
	_, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "serve", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, err := io.WriteString(stdout, "up\n")
			close(ready)
			<-release
			return bgprocess.ProgramJobResult{}, err
		},
	})
	testutil.FailErr(t, "start program", err)
	<-ready
	defer close(release)
	now += 90 * time.Second
	rows, _, err := f.readers("session").ProcessDetails(t.Context(), recordrelations.Request{})
	if err != nil || len(rows) != 1 || rows[0].QuietMs == nil || *rows[0].QuietMs != 90_000 {
		t.Fatalf("details = %+v, err = %v, want 90000 ms of quiet", rows, err)
	}
}
