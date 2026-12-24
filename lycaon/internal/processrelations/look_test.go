package processrelations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/questionrelations"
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
		got.ended = got.ended || row["ended_at"] != nil || row["state"] == "done"
		got.rows = append(got.rows, row)
	}
	return got
}

// statement is the context of one statement, released with the test.
func statement(t *testing.T) context.Context {
	ctx := recordrelations.WithStatementScope(t.Context())
	t.Cleanup(recordrelations.StatementScopeFrom(ctx).End)
	return ctx
}

// Whatever pair of relations a statement reads, in whatever order, and
// wherever between the reads a command writes its last output, reaches a last
// host, is refused and ends: a statement that shows the command ended has all
// of what each relation will ever say about it.
func TestAStatementThatShowsAnEndHasAllOfIt(t *testing.T) {
	commands := relationsAboutCommands(t)
	if len(commands) < 2 {
		t.Fatalf("relations about a command = %+v", commands)
	}
	for _, first := range commands {
		for _, second := range commands {
			for reads := range 3 {
				t.Run(fmt.Sprintf("%s, %s, ends after %d reads", first.Name, second.Name, reads), func(t *testing.T) {
					pair := []recordrelations.Relation{first, second}
					f := newFixture(t, bgprocess.DefaultConfig())
					_, end := f.commandThatEndsLate(t)
					readers := f.readers("session")
					var got []answer
					during := statement(t)
					for i, relation := range pair {
						if i == reads {
							end()
						}
						got = append(got, readAnswer(during, t, readers, relation))
					}
					if reads == len(pair) {
						end()
					}
					shown := got[0].ended || got[1].ended
					next := statement(t)
					for i, relation := range pair {
						whole := readAnswer(next, t, readers, relation)
						if whole.ended != (slices.Contains(relation.Columns, "ended_at") || slices.Contains(relation.Columns, "state")) || len(whole.rows) == 0 {
							t.Fatalf("%s after the end = %+v", relation.Name, whole)
						}
						if (shown || reads == 0) && !reflect.DeepEqual(got[i], whole) {
							t.Fatalf("%s says\n%+v\nafter the end it says\n%+v", relation.Name, got[i], whole)
						}
					}
				})
			}
		}
	}
}

// relationsAboutCommands are the relations a session reads that have a row
// naming its command.
func relationsAboutCommands(t *testing.T) []recordrelations.Relation {
	t.Helper()
	f := newFixture(t, bgprocess.DefaultConfig())
	command, end := f.commandThatEndsLate(t)
	end()
	readers := f.readers("session")
	var about []recordrelations.Relation
	for _, relation := range recordrelations.All() {
		rows, _, err := readers.Read(t.Context(), relation.Name, recordrelations.Request{})
		if errors.Is(err, recordrelations.ErrNoReader) || errors.Is(err, questionrelations.ErrGuardUnavailable) {
			continue
		}
		testutil.FailErr(t, string(relation.Name), err)
		if slices.ContainsFunc(rows, func(values []any) bool { return slices.Contains(values, any(command)) }) {
			about = append(about, relation)
		}
	}
	return about
}

// commandThatEndsLate starts a command and returns its handle and what makes it
// do its last things and end.
func (f fixture) commandThatEndsLate(t *testing.T) (handle string, end func()) {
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
		refusals := confine.SandboxRefusals{Witness: confine.WitnessKernel, Omitted: 1, Refusals: []confine.SandboxRefusal{{Operation: "file-write-create", Target: "/last", Count: 1}}}
		lease.mu.Lock()
		lease.hosts, lease.refusals = hosts, refusals
		lease.mu.Unlock()
		settle(refusals, hosts)
		close(release)
		_, _, err := f.jobs.Lifecycle.Wait(context.WithoutCancel(t.Context()), "session", handle)
		testutil.FailErr(t, "wait", err)
	})
	t.Cleanup(end)
	return handle, end
}
