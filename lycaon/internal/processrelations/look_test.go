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
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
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
	read, refusals := source.Snapshot, 1
	source.Snapshot = func(ctx context.Context, fn func(*sql.Tx) error) error {
		refusals++
		lease.mu.Lock()
		lease.refusals = refused(refusals)
		lease.mu.Unlock()
		return read(ctx, fn)
	}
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

// A command whose text cannot be screened keeps what holds none of it, and
// each relation that leaves some out says for which command and how much. The
// other command's rows stand in all of them.
func TestACommandThatCannotBeScreenedHidesOnlyItsText(t *testing.T) {
	f := newFixture(t, bgprocess.DefaultConfig())
	f.jobs.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, func(_ context.Context, _, root string) error {
		if root == "locked" {
			return errors.New("protected values are locked")
		}
		return nil
	}))
	const line = "one line\n"
	release := make(chan struct{})
	defer close(release)
	start := func(root string) string {
		wrote := make(chan error, 1)
		task, err := f.jobs.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
			SessionID: "session", RootSessionID: root, ProjectID: testdbseed.DefaultProjectID, CommandLine: "make",
			Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				_, err := io.WriteString(stdout, line)
				wrote <- err
				<-release
				return bgprocess.ProgramJobResult{}, err
			},
		})
		testutil.FailErr(t, "start program", err)
		testutil.FailErr(t, "write output", <-wrote)
		f.jobs.AttachProgramStage(t.Context(), "session", task, bgprocess.ProgramStage{
			Boundary: confine.Boundary{Applied: true}, Report: confine.Report{Confined: true},
			Lease: &stageLease{refusals: refused(2), hosts: []confine.EgressHost{{Host: "a.example", Port: 443, Allowed: true, Attempts: 1}}},
		})
		return task
	}
	locked, open := start("locked"), start("open")
	readers := f.readers("session")
	details, _, err := readers.ProcessDetails(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read details", err)
	for _, row := range details {
		if row.Refusals == nil || *row.Refusals != 2 {
			t.Errorf("refusals of %s = %v, want 2", row.Id, row.Refusals)
		}
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, want := range map[recordrelations.Name]struct{ rows, hidden int }{
		recordrelations.ProcessDetails:  {rows: 1},
		recordrelations.Confinement:     {rows: 1},
		recordrelations.Network:         {rows: 1, hidden: 1},
		recordrelations.SandboxRefusals: {rows: 2, hidden: 2},
		recordrelations.Output:          {rows: 1, hidden: len(line)},
	} {
		key := "task_id"
		if name == recordrelations.ProcessDetails {
			key = "id"
		}
		read := func(task string) (rows int, gaps []recordrelations.CoverageEntry) {
			got, gaps, err := readers.Read(t.Context(), name, recordrelations.Request{Equal: map[string]any{key: task}})
			testutil.FailErr(t, string(name), err)
			for _, row := range got {
				if slices.Contains(row, any(task)) {
					rows++
				}
			}
			return rows, gaps
		}
		if rows, gaps := read(open); rows != want.rows || len(gaps) != 0 {
			t.Errorf("%s of the screened command: %d rows and gaps %+v, want %d rows", name, rows, gaps, want.rows)
		}
		kept, gap := want.rows, []recordrelations.CoverageEntry(nil)
		if want.hidden > 0 {
			kept, gap = 0, []recordrelations.CoverageEntry{{Relation: name, Reason: recordrelations.ReasonNotScreened, Subject: locked, Count: int64(want.hidden)}}
		}
		if rows, gaps := read(locked); rows != kept || !slices.Equal(gaps, gap) {
			t.Errorf("%s of the other: %d rows and gaps %+v, want %d and %+v", name, rows, gaps, kept, gap)
		}
		all, gaps, err := readers.Read(t.Context(), name, recordrelations.Request{})
		if err != nil || len(all) != want.rows+kept || !slices.Equal(gaps, gap) {
			t.Errorf("%s of both: %d rows, gaps %+v, err %v, want %d and %+v", name, len(all), gaps, err, want.rows+kept, gap)
		}
		if got, gaps, err := readers.Read(ended, name, recordrelations.Request{}); err == nil {
			t.Errorf("%s of a canceled read answers %+v with gaps %+v", name, got, gaps)
		}
	}
	// A read that goes on after the last number lacks nothing of what came before.
	_, gaps, err := readers.Output(t.Context(), recordrelations.Request{Above: map[string]int64{"seq": 2}})
	if err != nil || len(gaps) != 0 {
		t.Errorf("output after the last number: gaps %+v, err %v", gaps, err)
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
