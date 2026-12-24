package processrelations

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/questionrelations"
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
	begin := func(ctx context.Context) (processruns.Moment, func(), error) {
		at, err := f.jobs.Moment(ctx, func() (*sql.Tx, error) {
			return f.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		})
		if err != nil {
			return at, nil, err
		}
		return at, func() { _ = at.Tx.Rollback() }, nil
	}
	shared := func(ctx context.Context) (processruns.Moment, func(), error) {
		return recordrelations.Shared(ctx, f.jobs, begin)
	}
	in := func(open func(context.Context) (processruns.Moment, func(), error)) func(context.Context, func(processruns.Moment) error) error {
		return func(ctx context.Context, read func(processruns.Moment) error) error {
			at, release, err := open(ctx)
			if err != nil {
				return err
			}
			defer release()
			return read(at)
		}
	}
	Bind(readers, Source{SessionID: session, Jobs: f.jobs, Latest: in(begin), Statement: in(shared)})
	questionrelations.BindReaders(readers, func(ctx context.Context) (questionrelations.ReaderContext, error) {
		at, release, err := shared(ctx)
		return questionrelations.ReaderContext{
			Tx: at.Tx, Commands: at.Live, Release: release,
			Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: session}},
		}, err
	})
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
	for _, row := range rows {
		_, gaps, err := read(t.Context(), recordrelations.Request{Equal: map[string]any{"offset": row.Offset}})
		if err != nil || len(gaps) > 0 {
			t.Fatalf("retained row at %d: gaps = %+v, err = %v", row.Offset, gaps, err)
		}
		if _, gaps, err := read(t.Context(), recordrelations.Request{Equal: map[string]any{"seq": row.Seq}}); err != nil || len(gaps) > 0 {
			t.Fatalf("retained row %d: gaps = %+v, err = %v", row.Seq, gaps, err)
		}
		if _, gaps, err = read(t.Context(), recordrelations.Request{Above: map[string]int64{"seq": row.Seq - 1}}); err != nil || len(gaps) > 0 {
			t.Fatalf("from the retained row %d on: gaps = %+v, err = %v", row.Seq, gaps, err)
		}
	}
	if _, gaps, err = read(t.Context(), recordrelations.Request{Equal: map[string]any{"offset": head - 1}}); err != nil || lost(gaps, task) != 1 {
		t.Fatalf("dropped row: gaps = %+v, err = %v", gaps, err)
	}
	if _, gaps, err = read(t.Context(), recordrelations.Request{Equal: map[string]any{"seq": rows[0].Seq - 1}}); err != nil || lost(gaps, task) == 0 {
		t.Fatalf("dropped number: gaps = %+v, err = %v", gaps, err)
	}
	_, gaps, err = read(t.Context(), recordrelations.Request{Equal: map[string]any{"epoch": "an earlier start"}})
	if err != nil || lost(gaps, "an earlier start") == 0 {
		t.Fatalf("another epoch: gaps = %+v, err = %v", gaps, err)
	}
}

// Output held back until it can be screened is a gap of its own task alone, and
// a reader that continues by number is told what it did not get of the others.
func TestHeldOutputIsAGapOfItsOwnTask(t *testing.T) {
	const secret = "sk-proj-0123456789abcdef0123456789abcdef"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	f := newFixture(t, bgprocess.DefaultConfig())
	f.jobs.Output.SetCaptureProjector(captureprojection.New(matcher, nil))
	begun := "token " + secret[:20]
	wrote, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	held, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "serve", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, err := io.WriteString(stdout, begun)
			close(wrote)
			<-release
			return bgprocess.ProgramJobResult{}, err
		},
	})
	testutil.FailErr(t, "start program", err)
	<-wrote
	other := f.run(t, "other\n")
	settling := func(task string, count int) []recordrelations.Incomplete {
		return []recordrelations.Incomplete{{Reason: recordrelations.ReasonSettling, Subject: task, Count: int64(count)}}
	}
	for _, tc := range []struct {
		name string
		req  recordrelations.Request
		text string
		gaps []recordrelations.Incomplete
	}{
		{"every task", recordrelations.Request{}, "other\n", settling(held, len(begun))},
		{"the other task", recordrelations.Request{Equal: map[string]any{"task_id": other}}, "other\n", nil},
		{"the other task by number", recordrelations.Request{Equal: map[string]any{"task_id": other}, Above: map[string]int64{"seq": 0}}, "other\n", nil},
		{"the held row", recordrelations.Request{Equal: map[string]any{"seq": int64(1)}}, "other\n", settling(held, len(begun))},
		{"the row after it", recordrelations.Request{Equal: map[string]any{"seq": int64(2)}}, "other\n", nil},
		{"every task by number", recordrelations.Request{Above: map[string]int64{"seq": 0}}, "", append(settling(held, len(begun)), settling(other, len("other\n"))...)},
	} {
		rows, gaps, err := f.readers("session").Output(t.Context(), tc.req)
		testutil.FailErr(t, tc.name, err)
		text := ""
		for _, row := range rows {
			text += row.Text
		}
		byTask := func(a, b recordrelations.Incomplete) int { return strings.Compare(a.Subject, b.Subject) }
		slices.SortFunc(gaps, byTask)
		slices.SortFunc(tc.gaps, byTask)
		if text != tc.text || !slices.Equal(gaps, tc.gaps) {
			t.Fatalf("%s: read %q with gaps %+v, want %q with %+v", tc.name, text, gaps, tc.text, tc.gaps)
		}
	}
	finish()
	_, _, err = f.jobs.Lifecycle.Wait(t.Context(), "session", held)
	testutil.FailErr(t, "wait", err)
	rows, gaps, err := f.readers("session").Output(t.Context(), recordrelations.Request{Above: map[string]int64{"seq": 0}})
	if err != nil || len(rows) != 2 || len(gaps) != 0 {
		t.Fatalf("after the end: rows = %+v, gaps = %+v, err = %v", rows, gaps, err)
	}
}

// The bytes of a character not yet whole are missing from a read of all
// output, but not from one that continues after a number.
func TestAnUnfinishedCharacterIsHeldBack(t *testing.T) {
	f := newFixture(t, bgprocess.DefaultConfig())
	wrote, release := make(chan struct{}), make(chan struct{})
	task, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "serve", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, err := io.WriteString(stdout, "up\n"+"漢"[:2])
			close(wrote)
			<-release
			return bgprocess.ProgramJobResult{}, err
		},
	})
	testutil.FailErr(t, "start program", err)
	<-wrote
	defer close(release)
	read := f.readers("session").Output
	want := []recordrelations.Incomplete{{Reason: recordrelations.ReasonSettling, Subject: task, Count: 2}}
	if rows, gaps, err := read(t.Context(), recordrelations.Request{}); err != nil || len(rows) != 1 || !slices.Equal(gaps, want) {
		t.Fatalf("rows = %+v, gaps = %+v, err = %v, want two bytes held", rows, gaps, err)
	}
	if rows, gaps, err := read(t.Context(), recordrelations.Request{Above: map[string]int64{"seq": 1}}); err != nil || len(gaps) != 0 {
		t.Fatalf("after the first number: rows = %+v, gaps = %+v, err = %v, want no gap", rows, gaps, err)
	}
}

// What the host saw of a job and had no room to keep is a gap of the relation
// that would have named it.
func TestOmittedObservationsAreGapsOfTheirRelation(t *testing.T) {
	f := newFixture(t, bgprocess.DefaultConfig())
	task, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "make",
		History: bgprocess.ProgramHistory{
			Boundary: confine.Boundary{Applied: true}, Report: confine.Report{Confined: true},
			Network: []confine.EgressHost{{Host: "a.example", Port: 443, Attempts: 1}}, NetworkOmitted: 3,
			Settled: confine.SandboxRefusals{Witness: confine.WitnessKernel, Omitted: 2},
		},
		Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start program", err)
	readers := f.readers("session")
	hosts, unnamed, err := readers.Network(t.Context(), recordrelations.Request{})
	if err != nil || len(hosts) != 1 || lost(unnamed, task) != 3 {
		t.Fatalf("network = %+v, gaps = %+v, err = %v, want three connections missing", hosts, unnamed, err)
	}
	_, unnamed, err = readers.SandboxRefusals(t.Context(), recordrelations.Request{})
	if err != nil || lost(unnamed, task) != 2 {
		t.Fatalf("refusal gaps = %+v, err = %v, want two missing", unnamed, err)
	}
	if _, gaps, err := readers.Confinement(t.Context(), recordrelations.Request{}); err != nil || len(gaps) != 0 {
		t.Fatalf("confinement gaps = %+v, err = %v, want none", gaps, err)
	}
}

// A command whose refusal reports were lost is not one that was refused
// nothing: the list has a gap and the count is unknown, while it runs and after.
func TestLostRefusalReportsAreNotNone(t *testing.T) {
	for _, lostReports := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%t", lostReports), func(t *testing.T) {
			f := newFixture(t, bgprocess.DefaultConfig())
			release := make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			task, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
				SessionID: "session", CommandLine: "make",
				History: bgprocess.ProgramHistory{
					Boundary: confine.Boundary{Applied: true}, Report: confine.Report{Confined: true},
					Settled: confine.SandboxRefusals{Witness: confine.WitnessIncomplete, Lost: lostReports},
				},
				Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
					<-release
					return bgprocess.ProgramJobResult{}, nil
				},
			})
			testutil.FailErr(t, "start program", err)
			readers := f.readers("session")
			check := func(when string) {
				t.Helper()
				_, gaps, err := readers.SandboxRefusals(t.Context(), recordrelations.Request{})
				if err != nil || (lost(gaps, task) > 0) != lostReports {
					t.Fatalf("%s: refusal gaps = %+v, err = %v", when, gaps, err)
				}
				details, _, err := readers.ProcessDetails(t.Context(), recordrelations.Request{})
				if err != nil || len(details) != 1 || (details[0].Refusals == nil) != lostReports {
					t.Fatalf("%s: details = %+v, err = %v", when, details, err)
				}
			}
			check("running")
			finish()
			_, _, err = f.jobs.Lifecycle.Wait(t.Context(), "session", task)
			testutil.FailErr(t, "wait", err)
			check("ended")
		})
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
	change := func(statement string) {
		tx, err := f.database.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin", err)
		_, err = tx.ExecContext(t.Context(), statement)
		testutil.FailErr(t, statement, err)
		testutil.FailErr(t, "commit", tx.Commit())
	}
	if !recorded {
		change(`CREATE TRIGGER refuse_ends BEFORE UPDATE OF outcome ON process_runs
			WHEN NEW.outcome IS NOT NULL BEGIN SELECT RAISE(ABORT, 'refused'); END`)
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
	details, gaps, err := f.readers("session").ProcessDetails(t.Context(), recordrelations.Request{})
	if err != nil || len(details) != 2 {
		t.Fatalf("details = %+v, err = %v, want both runs", details, err)
	}
	var unrecorded []recordrelations.Incomplete
	if !recorded {
		for _, detail := range details {
			unrecorded = append(unrecorded, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: detail.Id, Count: 1})
		}
	}
	if !slices.Equal(gaps, unrecorded) {
		t.Fatalf("gaps = %+v, want %+v", gaps, unrecorded)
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
	if !recorded {
		// The next read writes the owed ends itself.
		change(`DROP TRIGGER refuse_ends`)
		if _, gaps, err := f.readers("session").ProcessDetails(t.Context(), recordrelations.Request{}); err != nil || len(gaps) != 0 {
			t.Fatalf("once recorded: gaps = %+v, err = %v", gaps, err)
		}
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
