package processrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// stageLease reports what a running stage has reached and been refused.
type stageLease struct {
	mu       sync.Mutex
	hosts    []confine.EgressHost
	refusals confine.SandboxRefusals
}

func (l *stageLease) ObservedHosts() []confine.EgressHost {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hosts
}
func (l *stageLease) HostsOmitted() int { return 0 }
func (l *stageLease) LineageID() string { return "" }
func (l *stageLease) OnRefusal(func())  {}
func (l *stageLease) Refusals() confine.SandboxRefusals {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refusals
}

// answer is what one relation says in a statement. quiet_ms counts on between
// two reads and is left out.
type answer struct {
	rows  []map[string]any
	gaps  []recordrelations.CoverageEntry
	ended bool
}

func readAnswer(ctx context.Context, t *testing.T, readers *recordrelations.Readers, relation recordrelations.Relation) answer {
	t.Helper()
	rows, gaps, err := readers.Read(ctx, relation.Name, recordrelations.Request{})
	testutil.FailErr(t, string(relation.Name), err)
	got := answer{gaps: gaps}
	for _, values := range rows {
		row := map[string]any{}
		for i, column := range relation.Columns {
			if column != "quiet_ms" {
				row[column] = values[i]
			}
		}
		got.ended = got.ended || row["ended_at"] != nil
		got.rows = append(got.rows, row)
	}
	return got
}

// Whatever pair of relations a statement reads, in whatever order, and
// wherever between the reads a command writes its last output, reaches a last
// host, is refused and ends: a statement sees one moment. It says of the command
// what it said before the end, or all it will ever say.
func TestAStatementSeesOneMoment(t *testing.T) {
	var commands []recordrelations.Relation
	bound := newFixture(t, bgprocess.DefaultConfig()).readers("session")
	for _, relation := range recordrelations.All() {
		if _, _, err := bound.Read(t.Context(), relation.Name, recordrelations.Request{}); !errors.Is(err, recordrelations.ErrNoReader) {
			commands = append(commands, relation)
		}
	}
	for _, first := range commands {
		for _, second := range commands {
			for reads := range 3 {
				t.Run(fmt.Sprintf("%s, %s, ends after %d reads", first.Name, second.Name, reads), func(t *testing.T) {
					pair := []recordrelations.Relation{first, second}
					f := newFixture(t, bgprocess.DefaultConfig())
					end := f.commandThatEndsLate(t)
					readers := f.readers("session")
					var got, before []answer
					for _, relation := range pair {
						before = append(before, readAnswer(recordrelations.WithStatementScope(t.Context()), t, readers, relation))
					}
					statement := recordrelations.WithStatementScope(t.Context())
					for i, relation := range pair {
						if i == reads {
							end()
						}
						got = append(got, readAnswer(statement, t, readers, relation))
					}
					if reads == len(pair) {
						end()
					}
					next := recordrelations.WithStatementScope(t.Context())
					for i, relation := range pair {
						whole := readAnswer(next, t, readers, relation)
						if whole.ended != slices.Contains(relation.Columns, "ended_at") || len(whole.rows) == 0 {
							t.Fatalf("%s after the end = %+v", relation.Name, whole)
						}
						want := before[i]
						if reads == 0 {
							want = whole
						}
						if !reflect.DeepEqual(got[i], want) {
							t.Fatalf("%s says\n%+v\nwant\n%+v", relation.Name, got[i], want)
						}
					}
				})
			}
		}
	}
}

// A running command's number of refusals is that of its rows in the same
// statement, also when one is refused while the statement takes its look.
func TestARunningCommandsNumberIsThatOfItsRows(t *testing.T) {
	f := newFixture(t, bgprocess.DefaultConfig())
	release := make(chan struct{})
	defer close(release)
	task, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "make", Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
			<-release
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start program", err)
	lease := &stageLease{refusals: refused(1)}
	f.jobs.AttachProgramStage(t.Context(), "session", task, bgprocess.ProgramStage{
		Boundary: confine.Boundary{Applied: true}, Report: confine.Report{Confined: true}, Lease: lease,
	})
	source := f.source("session")
	refusals := 1
	source.Database = &atSnapshot{Store: f.database, before: func() {
		refusals++
		lease.mu.Lock()
		lease.refusals = refused(refusals)
		lease.mu.Unlock()
	}}
	readers := &recordrelations.Readers{}
	Bind(readers, source)
	statement := recordrelations.WithStatementScope(t.Context())
	details, _, err := readers.ProcessDetails(statement, recordrelations.Request{})
	testutil.FailErr(t, "read details", err)
	rows, _, err := readers.SandboxRefusals(statement, recordrelations.Request{})
	if err != nil || len(details) != 1 || details[0].Refusals == nil || *details[0].Refusals != int64(len(rows)) || len(rows) == 0 {
		t.Fatalf("details = %+v, rows = %+v, err = %v", details, rows, err)
	}
}

// commandThatEndsLate starts a command and returns what makes it do its last
// things and end.
func (f fixture) commandThatEndsLate(t *testing.T) (end func()) {
	t.Helper()
	release := make(chan struct{})
	handle, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "make", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-release
			_, err := io.WriteString(stdout, "last line\n")
			return bgprocess.ProgramJobResult{ExitCode: 3}, err
		},
	})
	testutil.FailErr(t, "start program", err)
	lease := &stageLease{refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel}}
	settle := f.jobs.AttachProgramStage(t.Context(), "session", handle, bgprocess.ProgramStage{
		Boundary: confine.Boundary{Applied: true}, Report: confine.Report{Confined: true}, Lease: lease,
	})
	end = sync.OnceFunc(func() {
		hosts := []confine.EgressHost{{Host: "last.example", Port: 443, Attempts: 1}}
		refusals := confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{{Operation: "file-write-create", Target: "/last", Count: 1}}}
		lease.mu.Lock()
		lease.hosts, lease.refusals = hosts, refusals
		lease.mu.Unlock()
		settle(refusals, hosts)
		close(release)
		_, _, err := f.jobs.Lifecycle.Wait(context.WithoutCancel(t.Context()), "session", handle)
		testutil.FailErr(t, "wait", err)
	})
	t.Cleanup(end)
	return end
}

type atSnapshot struct {
	*db.Store
	before func()
}

func (a *atSnapshot) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	a.before()
	return a.Store.BeginReadTx(ctx)
}

func TestCommandRowsShareAnEarlierReadersTransaction(t *testing.T) {
	f := newFixture(t, bgprocess.DefaultConfig())
	first := f.run(t, "first\n")
	ctx, scope := db.WithReadScope(t.Context())
	defer scope.Close()
	view, err := db.OpenReadSnapshot(ctx, f.database)
	testutil.FailErr(t, "pin first relation", err)
	testutil.FailErr(t, "release first reader", view.Release())
	second := f.run(t, "second\n")
	readers := f.readers("session")
	for _, check := range []struct {
		ctx context.Context
		ids []string
	}{{ctx, []string{first}}, {t.Context(), []string{first, second}}} {
		details, _, err := readers.ProcessDetails(check.ctx, recordrelations.Request{})
		testutil.FailErr(t, "read details", err)
		rows, _, err := readers.Output(check.ctx, recordrelations.Request{})
		testutil.FailErr(t, "read output", err)
		if len(details) != len(check.ids) || len(rows) != len(check.ids) {
			t.Fatalf("want %v, got details %+v, output %+v", check.ids, details, rows)
		}
		for i, id := range check.ids {
			if !slices.ContainsFunc(details, func(row recordrelations.ProcessDetailsRow) bool { return row.Id == id }) || rows[i].TaskId != id {
				t.Fatalf("want %s, got details %+v, output %s", id, details, rows[i].TaskId)
			}
		}
	}
	var count int
	testutil.FailErr(t, "read again", view.Tx.QueryRowContext(ctx, "SELECT count(*) FROM process_runs").Scan(&count))
	if count != 1 {
		t.Fatalf("first reader now sees %d runs", count)
	}
}

func TestOutputCursorCannotPassAJobOutsideThePinnedSnapshot(t *testing.T) {
	f := newFixture(t, bgprocess.DefaultConfig())
	first, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	a, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "session", CommandLine: "watch", Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, err := io.WriteString(stdout, "first\n")
			close(first)
			<-release
			_, lastErr := io.WriteString(stdout, "last\n")
			return bgprocess.ProgramJobResult{}, errors.Join(err, lastErr)
		},
	})
	testutil.FailErr(t, "start producer", err)
	testutil.AwaitClosed(t, "first write", first)
	ctx, scope := db.WithReadScope(t.Context())
	defer scope.Close()
	view, err := db.OpenReadSnapshot(ctx, f.database)
	testutil.FailErr(t, "pin earlier relation", err)
	testutil.FailErr(t, "release earlier reader", view.Release())
	b := f.run(t, "middle\n")
	resume()
	_, _, err = f.jobs.Lifecycle.Wait(t.Context(), "session", a)
	testutil.FailErr(t, "finish producer", err)
	read := f.readers("session").Output
	req := recordrelations.Request{Above: map[string]int64{"seq": 1}}
	rows, _, err := read(ctx, req)
	testutil.FailErr(t, "read pinned output", err)
	for _, row := range rows {
		if row.Seq > 1 {
			t.Fatalf("cursor passed an unseen job: %+v", rows)
		}
	}
	rows, _, err = read(t.Context(), req)
	testutil.FailErr(t, "continue in a new statement", err)
	var continued []string
	for _, row := range rows {
		if row.Seq > 1 {
			continued = append(continued, row.TaskId)
		}
	}
	if !slices.Equal(continued, []string{b, a}) {
		t.Fatalf("continued output = %+v, want intervening job then original producer", rows)
	}
}
