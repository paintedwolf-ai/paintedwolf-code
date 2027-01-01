package planrows_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// checkHistory plays one order of changes and keeps what each check was when it
// was last observed.
type checkHistory struct {
	*fixture
	item int64
	want []progress.Check
	// run is the check that a run was started for and has not decided yet.
	run *progress.VerificationRecord
}

func (h *checkHistory) start() {
	h.t.Helper()
	item := h.fixture.item("work", "pending", nil)
	h.must(item, h.fixture.item("other work", "pending", nil))
	h.item, h.want = item.ID.(int64), nil
}

func (h *checkHistory) current() *progress.VerificationRecord {
	if len(h.want) == 0 {
		return nil
	}
	return h.want[len(h.want)-1].Record
}

func (h *checkHistory) declare() {
	h.t.Helper()
	check := h.check(h.item)
	h.must(check)
	number := uint64(check.ID.(int64))
	if len(h.want) > 0 {
		h.want[len(h.want)-1].SupersededBy = number
	}
	got := h.read()
	last := got[len(got)-1]
	if last.Record.CheckID != number || last.Record.Decision.Status != api.VerificationDecisionUnverified || len(last.Record.History) != 0 {
		h.t.Fatalf("new check %d starts as %+v", number, last.Record)
	}
	h.want = append(h.want, last)
}

// startRun begins a run for the item's current check.
func (h *checkHistory) startRun() {
	h.t.Helper()
	h.run = h.current()
}

// observe ends the run in progress, or one that started just now.
func (h *checkHistory) observe(receipt, result string) {
	h.t.Helper()
	was := h.run
	h.run = nil
	if was == nil {
		was = h.current()
	}
	if was == nil {
		return
	}
	out, err := h.plans.See(h.t.Context(), session, progress.Observed{Artifact: was.Objective.Artifact, Observation: progress.VerificationObservation{
		CheckID: was.CheckID, ReceiptID: receipt, Objective: was.Objective, Method: progress.VerificationMethodTestSuite,
		Selector: "./...", Observed: result, Count: 3, Executed: true,
	}})
	testutil.FailErr(h.t, "observe "+receipt, err)
	now := out.ObservedCheck
	if now.Record.CheckID != was.CheckID || now.Record.Decision.ReceiptID != receipt {
		h.t.Fatalf("receipt %s of check %d left %+v", receipt, was.CheckID, now.Record)
	}
	at := slices.IndexFunc(h.want, func(c progress.Check) bool { return c.Record.CheckID == was.CheckID })
	if at < 0 {
		return
	}
	if want := h.want[at]; len(now.Record.History) != len(want.Record.History)+1 || now.SupersededBy != want.SupersededBy {
		h.t.Fatalf("receipt %s left %+v, superseded by %d", receipt, now.Record, now.SupersededBy)
	}
	for _, c := range h.read() {
		if c.Record.CheckID == was.CheckID {
			h.want[at] = c
		}
	}
}

func (h *checkHistory) giveUp() {
	h.t.Helper()
	h.must(h.update(0, map[string]any{"state": "na"}))
	was := h.current()
	if was == nil || was.Decision.Status != api.VerificationDecisionUnverified {
		return
	}
	next := *was
	next.Decision = h.snapshot().Rows[0].Verification.Decision
	if next.Decision.Status != api.VerificationDecisionSkipped {
		h.t.Fatalf("a check nobody will run is %+v", next.Decision)
	}
	h.want[len(h.want)-1].Record = &next
}

// read opens the plan anew, as after a restart, and returns what others can see
// of its checks.
func (h *checkHistory) read() []progress.Check {
	h.t.Helper()
	_, got, err := progress.NewSQLStore(h.bench.DB()).Plan(h.t.Context(), session)
	testutil.FailErr(h.t, "read checks", err)
	for i, c := range got {
		got[i] = progress.Check{ItemID: c.ItemID, SupersededBy: c.SupersededBy, Record: c.Record}
	}
	return got
}

// In every order of declaring, starting and ending runs, giving up and starting
// the plan over, a run decides only the check it was started for.
func TestEachCheckKeepsItsOwnDecisionInEveryOrder(t *testing.T) {
	steps := []func(*checkHistory, int){
		func(h *checkHistory, _ int) { h.declare() },
		func(h *checkHistory, _ int) { h.startRun() },
		func(h *checkHistory, i int) { h.observe(fmt.Sprintf("pass-%d", i), "pass") },
		func(h *checkHistory, i int) { h.observe(fmt.Sprintf("fail-%d", i), "fail") },
		func(h *checkHistory, _ int) { h.giveUp() },
		func(h *checkHistory, _ int) {
			testutil.FailErr(h.t, "start over", h.plans.Clear(h.t.Context(), session))
			h.start()
		},
	}
	const length = 3
	orders := 1
	for range length {
		orders *= len(steps)
	}
	h := &checkHistory{fixture: newFixture(t)}
	for order := range orders {
		testutil.FailErr(t, "start over", h.plans.Clear(t.Context(), session))
		h.start()
		h.declare()
		h.startRun()
		for i, rest := 0, order; i < length; i, rest = i+1, rest/len(steps) {
			steps[rest%len(steps)](h, order*length+i)
			if got := h.read(); len(got) != len(h.want) || len(got) > 0 && !reflect.DeepEqual(got, h.want) {
				t.Fatalf("order %d step %d: checks %+v, want %+v", order, i, got, h.want)
			}
		}
	}
}

// A change of the plan reads the project's files only for a check that is about
// them as they are now, and once for all of a commit's checks.
func TestOnlyACheckOfTheFilesAsTheyAreReadsThem(t *testing.T) {
	f := newFixture(t)
	now := progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: "digest", Version: "rev"}
	readings := 0
	f.content = func(context.Context, progress.VerificationArtifact) (progress.VerificationArtifact, bool, error) {
		readings++
		return now, true, nil
	}
	testutil.FailErr(t, "plan", f.commit(f.item("first", "pending", nil), f.item("second", "pending", nil), f.item("third", "pending", nil)))
	testutil.FailErr(t, "tick", f.commit(f.update(0, map[string]any{"state": "done"})))
	testutil.FailErr(t, "check of a stated version", f.commit(f.check(2)))
	if readings != 0 {
		t.Fatalf("read the files %d times without a check of them", readings)
	}
	current := func(values map[string]any) { values["artifact_identity"], values["artifact_version"] = nil, nil }
	testutil.FailErr(t, "checks of the files as they are", f.commit(f.check(2, current), f.check(3, current)))
	if readings != 1 {
		t.Errorf("read the files %d times for one commit, want once", readings)
	}
	for _, row := range f.snapshot().Rows[1:] {
		if row.Verification == nil || row.Verification.Objective.Artifact != now {
			t.Errorf("item %s is checked against %+v, want %+v", row.ID, row.Verification, now)
		}
	}
}
