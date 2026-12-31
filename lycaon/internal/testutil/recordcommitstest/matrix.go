package recordcommitstest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Parts are what one commit asks for and how its transaction is written.
type Parts struct {
	Commit, End bool
	// Savepoint opens the transaction with SAVEPOINT, so the outer RELEASE is
	// its commit.
	Savepoint bool
}

// AllParts are the shapes a commit can have.
func AllParts() []Parts {
	return []Parts{
		{Commit: true}, {End: true}, {Commit: true, End: true},
		{Commit: true, Savepoint: true}, {End: true, Savepoint: true}, {Commit: true, End: true, Savepoint: true},
	}
}

func (p Parts) String() string {
	name := "both parts"
	if !p.End {
		name = "commit part"
	} else if !p.Commit {
		name = "end part"
	}
	if p.Savepoint {
		name += " released"
	}
	return name
}

// Statements is one transaction that runs extra and then asks for the parts.
// schema qualifies the record relations.
func (p Parts) Statements(schema, row string, extra ...string) []string {
	begin, end := "BEGIN", "COMMIT"
	if p.Savepoint {
		begin, end = "SAVEPOINT outermost", "RELEASE outermost"
	}
	out := append([]string{begin}, extra...)
	if p.Commit {
		out = append(out, "INSERT INTO "+schema+"shared_findings(summary, body) VALUES ('"+row+"', 'b')")
	}
	if p.End {
		out = append(out, "INSERT INTO "+schema+"host_resources(name) VALUES ('"+row+"')")
	}
	return append(out, end)
}

// SQL is Statements as one script.
func (p Parts) SQL(schema, row string, extra ...string) string {
	return strings.Join(p.Statements(schema, row, extra...), "; ")
}

// Report is what the agent was told about one tool call.
type Report struct {
	Err error
	// Uncertain means the host said it does not know.
	Uncertain bool
	// Confirmed counts the commits the report says must not run again.
	Confirmed int
}

// Surface runs tool calls against one bench.
type Surface struct {
	// Call runs one transaction with the parts as a whole tool call.
	Call func(operation, row string, parts Parts) Report
	// RootRows counts what the operation left in the root, read from its file.
	// Nil means the calls change no root.
	RootRows func(operation string) int
}

// followUps are what can meet the state a fault left.
var followUps = []struct {
	name string
	// repeats means the follow-up writes the first call's own row again.
	repeats bool
	run     func(t *testing.T, b *Bench, s Surface, operation string, parts Parts)
}{
	{"startup recovery", false, func(t *testing.T, b *Bench, _ Surface, _ string, _ Parts) {
		testutil.FailErr(t, "recover", b.Store.RecoverAll(t.Context()))
	}},
	{"two recoverers", false, func(t *testing.T, b *Bench, _ Surface, _ string, _ Parts) {
		var group sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			store := b.NewStore()
			group.Go(func() { errs[i] = store.RecoverAll(context.Background()) })
		}
		group.Wait()
		testutil.FailErr(t, "recover twice at once", errors.Join(errs...))
	}},
	{"next write", false, func(t *testing.T, b *Bench, s Surface, operation string, parts Parts) {
		next := operation + "-next"
		testutil.FailErr(t, "next write", s.Call(next, next, parts).Err)
		requireOnce(t, b, s, next, parts, 1)
	}},
	{"same program again", true, func(t *testing.T, b *Bench, s Surface, operation string, parts Parts) {
		if r := s.Call(operation, operation, parts); r.Err == nil {
			requireTrue(t, b, operation, operation, parts, r)
		}
	}},
	{"another program under the same operation", false, func(t *testing.T, b *Bench, s Surface, operation string, parts Parts) {
		row := operation + "-other"
		// A refusal may count the commits the first program made.
		if r := s.Call(operation, row, parts); r.Err == nil || r.Confirmed == 0 {
			requireTrue(t, b, operation, row, parts, r)
		}
	}},
}

// Matrix runs every fault at every durable step of a call, for every shape of
// commit and everything that can follow. Whatever happens, a commit's effects
// exist exactly once if it committed and not at all if it did not, the call's
// report is true, and nothing stays unsettled.
func Matrix(t *testing.T, b *Bench, s Surface) {
	t.Helper()
	n := 0
	for _, parts := range AllParts() {
		b.Faults.Arm(0, NoFault)
		n++
		clean := fmt.Sprintf("op-%d", n)
		testutil.FailErr(t, "undisturbed call", s.Call(clean, clean, parts).Err)
		requireOnce(t, b, s, clean, parts, 1)
		steps := b.Faults.Steps()
		if steps == 0 {
			t.Fatalf("%s: a call took no durable step", parts)
		}
		for step := 1; step <= steps; step++ {
			for _, fault := range AllFaults() {
				for _, follow := range followUps {
					n++
					operation := fmt.Sprintf("op-%d", n)
					t.Run(fmt.Sprintf("%s/step %d %s/%s", parts, step, fault, follow.name), func(t *testing.T) {
						b.Faults.Arm(step, fault)
						report := s.Call(operation, operation, parts)
						if got := b.Faults.Steps(); got < step {
							t.Fatalf("the call took %d steps and never met the fault", got)
						}
						if fault.Crashes() {
							b.Open()
						}
						b.Faults.Arm(0, NoFault)
						if !fault.Crashes() {
							requireTrue(t, b, operation, operation, parts, report)
						}
						follow.run(t, b, s, operation, parts)
						if fault.Crashes() && !follow.repeats {
							// What a crash left open is settled now, and a report
							// that claimed an outcome must agree with it.
							requireTrue(t, b, operation, operation, parts, report)
						}
						want := 0
						if s.RootRows != nil {
							want = s.RootRows(operation)
						} else if b.Records(operation) > 0 {
							want = 1
						}
						requireOnce(t, b, s, operation, parts, want)
						if left := b.Unsettled(); len(left) != 0 {
							t.Fatalf("unsettled records %v", left)
						}
					})
				}
			}
		}
	}
}

// requireOnce checks that every part of the operation has exactly want effects.
func requireOnce(t *testing.T, b *Bench, s Surface, operation string, parts Parts, want int) {
	t.Helper()
	if want > 1 {
		t.Fatalf("%s committed %d times", operation, want)
	}
	if s.RootRows != nil && s.RootRows(operation) != want {
		t.Fatalf("%s left %d root rows, want %d", operation, s.RootRows(operation), want)
	}
	commit, end := b.Effects(Findings, operation), b.Effects(Resources, operation)
	if parts.Commit && len(commit) != want || !parts.Commit && len(commit) != 0 {
		t.Fatalf("%s: commit part applied %v, want %d", operation, commit, want)
	}
	if parts.End && len(end) != want || !parts.End && len(end) != 0 {
		t.Fatalf("%s: end part applied %v, want %d", operation, end, want)
	}
}

// requireTrue checks a report against what the call's own row left behind.
func requireTrue(t *testing.T, b *Bench, operation, row string, parts Parts, r Report) {
	t.Helper()
	commit := slices.Contains(b.Effects(Findings, operation), row)
	end := slices.Contains(b.Effects(Resources, operation), row)
	switch {
	case r.Err == nil:
		if commit != parts.Commit || end != parts.End {
			t.Fatalf("%s reported success with commit part %t and end part %t", operation, commit, end)
		}
	case r.Uncertain:
	case r.Confirmed > 0:
		if commit != parts.Commit {
			t.Fatalf("%s reported a commit that did not apply: %v", operation, r.Err)
		}
	case commit || end:
		t.Fatalf("%s reported no change and applied commit part %t and end part %t: %v", operation, commit, end, r.Err)
	}
}

// RequireNothing checks that a refused call changed nothing and said so.
func (b *Bench) RequireNothing(t *testing.T, operation string, r Report) {
	t.Helper()
	if r.Err == nil || r.Uncertain || r.Confirmed != 0 {
		t.Fatalf("%s was not refused: %+v", operation, r)
	}
	if n := len(b.Effects(Findings, operation)) + len(b.Effects(Resources, operation)) + b.Records(operation); n != 0 {
		t.Fatalf("%s left %d effects and records", operation, n)
	}
}
