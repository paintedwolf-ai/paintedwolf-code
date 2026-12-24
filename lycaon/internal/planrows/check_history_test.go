package planrows_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// checkHistory plays one order of changes and keeps what each check was when a
// later one replaced it.
type checkHistory struct {
	*fixture
	item int64
	want []progress.Check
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

func (h *checkHistory) observe(receipt, result string) {
	h.t.Helper()
	was := h.current()
	if was == nil {
		return
	}
	_, err := h.plans.Apply(h.t.Context(), session, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: was.Objective.Artifact,
		Observation: &progress.VerificationObservation{
			ReceiptID: receipt, Objective: was.Objective, Method: progress.VerificationMethodTestSuite,
			Selector: "./...", Observed: result, Count: 3, Executed: true,
		},
	})
	testutil.FailErr(h.t, "observe "+receipt, err)
	now := h.snapshot().Rows[0].Verification
	if len(now.History) != len(was.History)+1 || now.Decision.ReceiptID != receipt {
		h.t.Fatalf("receipt %s left %+v", receipt, now)
	}
	h.want[len(h.want)-1].Record = now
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

// In every order of declaring, deciding, giving up and starting the plan over,
// the plan shows each check with its own decisions only, and a replaced check
// stays what it was.
func TestEachCheckKeepsItsOwnDecisionInEveryOrder(t *testing.T) {
	steps := []func(*checkHistory, int){
		func(h *checkHistory, _ int) { h.declare() },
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
		for i, rest := 0, order; i < length; i, rest = i+1, rest/len(steps) {
			steps[rest%len(steps)](h, order*length+i)
			if got := h.read(); len(got) != len(h.want) || len(got) > 0 && !reflect.DeepEqual(got, h.want) {
				t.Fatalf("order %d step %d: checks %+v, want %+v", order, i, got, h.want)
			}
		}
	}
}
