package planrows_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// declaredTree is the content that every check of the fixture is about.
const declaredTree = "1"

// standingModel plays one order of changes to a single counted item and keeps
// only what a person watching the runs would know.
type standingModel struct {
	*fixture
	item     int64
	declared string
	tree     string
	// started is the tree when the run in progress began, and run its check.
	started string
	run     *progress.VerificationRecord
	// check numbers the item's present check, and verdict is what its own runs
	// established: "", "pass" or "fail".
	check   uint64
	verdict string
	// outcomes are what the finished runs established, by their receipts.
	outcomes map[string]string
	step     int
}

func (m *standingModel) begin() {
	m.t.Helper()
	testutil.FailErr(m.t, "clear", m.plans.Clear(m.t.Context(), session))
	// Orders are independent: the checks of one are not read again in the next.
	_, err := m.bench.DB().ExecContext(m.t.Context(), `DELETE FROM event_log WHERE session_id = ?`, session)
	testutil.FailErr(m.t, "clear events", err)
	item := m.fixture.item("work", "pending", nil)
	m.must(item, m.fixture.item("nice to have", "optional", nil))
	m.item, m.declared, m.tree = item.ID.(int64), "pending", declaredTree
	m.check, m.verdict, m.run, m.outcomes = 0, "", nil, map[string]string{}
}

func (m *standingModel) declare() {
	m.t.Helper()
	check := m.fixture.check(m.item)
	m.must(check)
	m.check, m.verdict = uint64(check.ID.(int64)), ""
}

func (m *standingModel) start() {
	m.t.Helper()
	m.run, m.started = m.snapshot().Rows[0].Verification, m.tree
}

func (m *standingModel) end(result string) {
	m.t.Helper()
	if m.run == nil {
		m.start()
	}
	run := m.run
	m.run = nil
	if run == nil {
		return
	}
	// A run is about the declared tree only if that was there throughout.
	ran := run.Objective.Artifact
	if ran.Version = m.tree; m.started != declaredTree {
		ran.Version = m.started
	}
	m.step++
	receipt := fmt.Sprintf("receipt-%d", m.step)
	_, err := m.plans.Apply(m.t.Context(), session, progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: ran,
		Observation: &progress.VerificationObservation{
			CheckID: run.CheckID, ReceiptID: receipt, Objective: run.Objective,
			Method: progress.VerificationMethodTestSuite, Selector: "./...", Observed: result, Count: 1, Executed: true,
		},
	})
	testutil.FailErr(m.t, "end run", err)
	m.outcomes[receipt] = "partial"
	if ran.Version == declaredTree {
		m.outcomes[receipt] = map[string]string{"pass": "succeeded", "fail": "failed"}[result]
	}
	switch {
	case run.CheckID != m.check:
	case ran.Version == declaredTree:
		m.verdict = result
	case m.verdict != "fail":
		m.verdict = ""
	}
}

func (m *standingModel) state(state string) {
	m.t.Helper()
	m.must(m.update(0, map[string]any{"state": state}))
	m.declared = state
}

// want returns the state and reason of every requirement, by its kind.
func (m *standingModel) want() map[string][2]string {
	if m.declared == "na" || m.declared == "optional" {
		return map[string][2]string{"plan": {"open", "no_items"}}
	}
	var check [2]string
	switch {
	case m.check == 0:
	case m.verdict == "fail":
		check = [2]string{"blocked", "check_failed"}
	case m.verdict == "":
		check = [2]string{"open", "check_pending"}
	case m.tree == "":
		check = [2]string{"unknown", "unreadable"}
	case m.tree != declaredTree:
		check = [2]string{"open", "source_changed"}
	default:
		check = [2]string{"met", ""}
	}
	item := check
	switch {
	case m.check == 0:
		item = [2]string{"unknown", "no_check"}
	case m.declared == "done" && check[0] != "met":
		item[1] = "declared_done_unverified"
	case check[0] == "open":
		item[1] = "check_pending"
	}
	plan := [2]string{"met", ""}
	if item[0] != "met" {
		plan = [2]string{item[0], "child_" + item[0]}
	}
	want := map[string][2]string{"plan_item": item, "plan": plan}
	if m.check != 0 {
		want["objective"] = check
	}
	return want
}

func (m *standingModel) read() (requirements map[string][2]string, runs map[string][2]string) {
	m.t.Helper()
	tx, err := m.bench.DB().BeginReadTx(m.t.Context())
	testutil.FailErr(m.t, "begin read", err)
	defer func() { _ = tx.Rollback() }()
	rc := questionrelations.ReaderContext{
		Tx: tx,
		Reach: recordrelations.Reach{
			Topology: recordrelations.Topology{SessionID: session},
			Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
		},
		Content: func(_ context.Context, declared progress.VerificationArtifact) (progress.VerificationArtifact, bool, error) {
			declared.Version = m.tree
			return declared, m.tree != "", nil
		},
	}
	got := map[string][2]string{}
	rows, _, err := questionrelations.ReadRequirements(m.t.Context(), rc, recordrelations.Request{})
	testutil.FailErr(m.t, "read requirements", err)
	for _, row := range rows {
		if row.Kind == "scans_settled" {
			continue
		}
		key := row.Kind
		if row.Subject != nil && row.Kind != "objective" && *row.Subject != fmt.Sprint(m.item) {
			key = "optional item"
		}
		var reason string
		if row.Reason != nil {
			reason = *row.Reason
		}
		got[key] = [2]string{row.State, reason}
	}
	return got, m.readRuns(rc)
}

// wantRuns returns the outcome of every run, and whether what it ran against is
// there now.
func (m *standingModel) wantRuns() map[string][2]string {
	want := map[string][2]string{}
	for receipt, outcome := range m.outcomes {
		same := "NULL"
		if outcome != "partial" && m.tree != "" {
			same = map[bool]string{true: "1", false: "0"}[m.tree == declaredTree]
		}
		want[receipt] = [2]string{outcome, same}
	}
	return want
}

func (m *standingModel) readRuns(rc questionrelations.ReaderContext) map[string][2]string {
	m.t.Helper()
	tasks, _, err := questionrelations.ReadTasks(m.t.Context(), rc, recordrelations.Request{Equal: map[string]any{"kind": "verification"}})
	testutil.FailErr(m.t, "read tasks", err)
	details, err := questionrelations.ReadVerificationDetails(m.t.Context(), rc, recordrelations.Request{})
	testutil.FailErr(m.t, "read details", err)
	outcomes := map[string]string{}
	for _, task := range tasks {
		outcomes[task.Id] = *task.Outcome
	}
	if len(outcomes) != len(details) {
		m.t.Fatalf("%d tasks and %d details of runs", len(outcomes), len(details))
	}
	got := map[string][2]string{}
	for _, detail := range details {
		same := "NULL"
		if detail.SameContent != nil {
			same = fmt.Sprint(*detail.SameContent)
		}
		got[*detail.ReceiptId] = [2]string{outcomes[detail.Id], same}
	}
	return got
}

// In every order of declaring, running, changing the tree and declaring the item
// done, a plan is met only while a run of its item's present check passed on the
// tree as it is now, and a run succeeded only on the content it was declared for.
func TestAPlanIsMetOnlyByAPassOnTheTreeAsItIs(t *testing.T) {
	steps := map[string]func(*standingModel){
		"declare a check":    (*standingModel).declare,
		"start a run":        (*standingModel).start,
		"end a run, passed":  func(m *standingModel) { m.end("pass") },
		"end a run, failed":  func(m *standingModel) { m.end("fail") },
		"change the tree":    func(m *standingModel) { m.tree = "2" },
		"restore the tree":   func(m *standingModel) { m.tree = declaredTree },
		"lose the tree":      func(m *standingModel) { m.tree = "" },
		"declare it done":    func(m *standingModel) { m.state("done") },
		"give the item up":   func(m *standingModel) { m.state("na") },
		"make it optional":   func(m *standingModel) { m.state("optional") },
		"declare it pending": func(m *standingModel) { m.state("pending") },
	}
	m := &standingModel{fixture: newFixture(t)}
	met := 0
	play := func(order ...string) {
		t.Helper()
		m.begin()
		for _, name := range order {
			steps[name](m)
		}
		got, runs := m.read()
		want, wantRuns := m.want(), m.wantRuns()
		if fmt.Sprint(got, runs) != fmt.Sprint(want, wantRuns) {
			t.Fatalf("%s: requirements %v and runs %v, want %v and %v", strings.Join(order, ", "), got, runs, want, wantRuns)
		}
		if want["plan"][0] == "met" {
			met++
		}
	}
	for first := range steps {
		for second := range steps {
			play(first, second)
			for third := range steps {
				play("declare a check", "start a run", first, second, third)
			}
		}
	}
	if met == 0 {
		t.Fatal("no order met the plan")
	}
}
