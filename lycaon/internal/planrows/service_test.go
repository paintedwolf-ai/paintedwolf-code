package planrows_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	planService = "plan"
	session     = "coordinator"
)

type fixture struct {
	t       *testing.T
	bench   *recordcommitstest.Bench
	plans   *progresstest.Store
	session string
	turn    string
	surface string
	content progress.ContentNow
	ops     int
}

func newFixture(t *testing.T, more ...string) *fixture {
	t.Helper()
	sessions := append([]string{session}, more...)
	b := recordcommitstest.New(t, sessions...)
	for _, id := range sessions {
		testdbseed.InsertWorkflowRun(t, b.DB(), "run-"+id, id, testdbseed.DefaultProjectID)
	}
	f := &fixture{t: t, bench: b, session: session, turn: "turn-1", plans: progresstest.Over(b.DB(), progress.NewSQLStore(b.DB(), sessionstore.NewSQL(b.DB())))}
	b.Services = map[string]recordcommits.Service{planService: &planrows.Service{Plans: f.plans.SQLStore}}
	b.Open()
	return f
}

func (f *fixture) snapshot() progress.Snapshot {
	f.t.Helper()
	s, err := f.plans.Snapshot(f.t.Context(), f.session)
	testutil.FailErr(f.t, "read plan", err)
	return s
}

func request(relation recordrelations.Name, op recordrelations.RequestOp, id int64, values map[string]any) recordrelations.WriteRequest {
	values["id"] = id
	return recordrelations.WriteRequest{Relation: relation, Service: planService, Op: op, ID: id, Values: values, Settles: recordrelations.SettleCommit}
}

// item is an INSERT INTO plan. It takes its number as the statement does.
func (f *fixture) item(label, state string, position any) recordrelations.WriteRequest {
	f.t.Helper()
	id, err := f.plans.MintItem(f.t.Context(), f.session)
	testutil.FailErr(f.t, "number item", err)
	return request(recordrelations.Plan, recordrelations.RequestInsert, id, map[string]any{"label": label, "state": state, "position": position})
}

// check is an INSERT INTO plan_checks.
func (f *fixture) check(item int64, change ...func(map[string]any)) recordrelations.WriteRequest {
	f.t.Helper()
	id, err := f.plans.MintCheck(f.t.Context(), f.session)
	testutil.FailErr(f.t, "number check", err)
	values := map[string]any{
		"plan_id": item, "kind": "suite", "artifact_kind": "source_tree", "artifact_identity": "tree", "artifact_version": "1",
		"selector": "./...", "expected": "pass",
	}
	for _, c := range change {
		c(values)
	}
	return request(recordrelations.PlanChecks, recordrelations.RequestInsert, id, values)
}

// update is an UPDATE of the item as it is now.
func (f *fixture) update(at int, set map[string]any) recordrelations.WriteRequest {
	f.t.Helper()
	row := f.snapshot().Rows[at]
	n, err := progress.ItemNumber(row.ID)
	testutil.FailErr(f.t, "item number", err)
	id := int64(n)
	before := map[string]any{"id": id, "label": row.Label, "state": row.State, "position": int64(at + 1)}
	values := map[string]any{"label": row.Label, "state": row.State, "position": int64(at + 1)}
	for column, v := range set {
		values[column] = v
	}
	r := request(recordrelations.Plan, recordrelations.RequestUpdate, id, values)
	r.ID, r.Before = nil, before
	return r
}

// remove is a DELETE of the item as it is now.
func (f *fixture) remove(at int) recordrelations.WriteRequest {
	r := f.update(at, nil)
	r.Op, r.Values = recordrelations.RequestDelete, nil
	return r
}

func (f *fixture) propose(requests ...recordrelations.WriteRequest) (*recordcommits.Call, *recordcommits.Proposal) {
	f.t.Helper()
	f.ops++
	op := fmt.Sprintf("op-%d", f.ops)
	call := f.bench.Store.Begin(f.session, "call-"+op, f.session)
	p, err := call.Propose(f.t.Context(), op, requests, recordcommitstest.Admit(map[string]recordcommits.Preparer{planService: planrows.Preparer{TurnID: f.turn, ReportTurn: progress.OnReportTurn(f.surface), Content: f.content}}))
	testutil.FailErr(f.t, "propose", err)
	return call, p
}

func (f *fixture) commit(requests ...recordrelations.WriteRequest) error {
	f.t.Helper()
	call, p := f.propose(requests...)
	return settle(f.t, call, p)
}

func settle(t *testing.T, call *recordcommits.Call, p *recordcommits.Proposal) error {
	record, err := call.Commit(t.Context(), p)
	_, endErr := call.End(t.Context())
	return errors.Join(err, record.Err(), endErr)
}

func (f *fixture) must(requests ...recordrelations.WriteRequest) {
	f.t.Helper()
	testutil.FailErr(f.t, "commit", f.commit(requests...))
}

func labels(s progress.Snapshot) []string {
	out := make([]string, len(s.Rows))
	for i, r := range s.Rows {
		out[i] = r.State + ":" + r.Label
	}
	return out
}

// reason is the refusal of a row, as one that the agent gets a sentence for.
func reason(err error) string {
	var refused *recordrelations.RequestInvalidError
	if errors.As(err, &refused) {
		return refused.Reason
	}
	return ""
}

// Edits of one commit leave the plan that their order says, and the chat shows each
// commit once.
func TestRowsEditThePlan(t *testing.T) {
	f := newFixture(t)
	for _, step := range []struct {
		rows func() []recordrelations.WriteRequest
		want []string
	}{
		{func() []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.item("survey", "pending", nil), f.item("build", "pending", nil), f.item("polish", "optional", nil)}
		}, []string{"p1 pending:survey", "p2 pending:build", "p3 optional:polish"}},
		{func() []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.item("review", "pending", nil)}
		}, []string{"p1 pending:survey", "p2 pending:build", "p4 pending:review", "p3 optional:polish"}},
		{func() []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.item("first", "pending", int64(1))}
		}, []string{"p5 pending:first", "p1 pending:survey", "p2 pending:build", "p4 pending:review", "p3 optional:polish"}},
		{func() []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.update(1, map[string]any{"state": "done"}), f.update(2, map[string]any{"label": " build it "})}
		}, []string{"p5 pending:first", "p1 done:survey", "p2 pending:build it", "p4 pending:review", "p3 optional:polish"}},
		{func() []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.remove(1), f.update(0, map[string]any{"state": "done"}), f.remove(3)}
		}, []string{"p5 done:first", "p2 pending:build it", "p3 optional:polish"}},
		{func() []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.remove(0), f.remove(1), f.remove(2), f.item("next request", "pending", nil)}
		}, []string{"p6 pending:next request"}},
	} {
		f.must(step.rows()...)
		var got []string
		for _, r := range f.snapshot().Rows {
			got = append(got, r.ID+" "+r.State+":"+r.Label)
		}
		if !slices.Equal(got, step.want) {
			t.Fatalf("rows left %v, want %v", got, step.want)
		}
	}
	messages, err := sessionstore.NewSQL(f.bench.DB()).GetMessages(t.Context(), session)
	testutil.FailErr(t, "read messages", err)
	var kinds []api.MessageKind
	for _, m := range messages {
		kinds = append(kinds, m.Kind)
	}
	if want := slices.Repeat([]api.MessageKind{api.MessageKindProgressUpdate}, 6); !slices.Equal(kinds, want) {
		t.Fatalf("the chat shows %v, want %v", kinds, want)
	}
}

// A check that names no artifact is about the source tree as it is when the row is
// written. Nothing else makes the host look at the tree.
func TestACheckWithoutAnArtifactIsAboutTheTreeAsItIs(t *testing.T) {
	bare := func(change ...func(map[string]any)) func(map[string]any) {
		return func(row map[string]any) {
			for _, column := range []string{"artifact_kind", "artifact_identity", "artifact_version"} {
				delete(row, column)
			}
			for _, c := range change {
				c(row)
			}
		}
	}
	tree := progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: "root", Version: "now"}
	for _, c := range []struct {
		name   string
		known  bool
		row    func(map[string]any)
		want   progress.VerificationArtifact
		reads  int
		reason progress.WriteRefusalReason
	}{
		{name: "nothing named", known: true, row: bare(), want: tree, reads: 1},
		{name: "the kind alone", known: true, row: bare(func(row map[string]any) { row["artifact_kind"] = "source_tree" }), want: tree, reads: 1},
		{name: "a named tree", known: true, row: func(map[string]any) {}, want: progress.VerificationArtifact{Kind: progress.VerificationArtifactSourceTree, Identity: "tree", Version: "1"}},
		{name: "a file without a version", known: true, row: bare(func(row map[string]any) { row["artifact_kind"], row["artifact_identity"] = "file", "a.pdf" }), reason: progress.WriteCheckInvalid},
		{name: "a tree that cannot be read", row: bare(), reads: 1, reason: progress.WriteCheckInvalid},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, reads := newFixture(t), 0
			f.content = func(context.Context, progress.VerificationArtifact) (progress.VerificationArtifact, bool, error) {
				reads++
				return tree, c.known, nil
			}
			f.must(f.item("work", "pending", nil))
			f.must(f.update(0, map[string]any{"label": "the work"}))
			if reads != 0 {
				t.Fatalf("an item read the tree %d times", reads)
			}
			err := f.commit(f.check(1, c.row))
			if reason(err) != string(c.reason) || c.reason == "" && err != nil {
				t.Fatalf("commit: %v, want %q", err, c.reason)
			}
			if reads != c.reads {
				t.Errorf("the check read the tree %d times, want %d", reads, c.reads)
			}
			if check := f.snapshot().Rows[0].Verification; c.reason == "" && check.Objective.Artifact != c.want {
				t.Errorf("the check is about %+v, want %+v", check.Objective.Artifact, c.want)
			}
		})
	}
}

// A refused part of a commit refuses all of it, whatever stands between them.
func TestAPlanCommitAppliesWholeOrNotAtAll(t *testing.T) {
	set := func(column string, v any) func(map[string]any) {
		return func(row map[string]any) { row[column] = v }
	}
	number := func(f *fixture, at int) int64 {
		n, err := progress.ItemNumber(f.snapshot().Rows[at].ID)
		testutil.FailErr(f.t, "item number", err)
		return int64(n)
	}
	for want, refused := range map[progress.WriteRefusalReason]func(*fixture) []recordrelations.WriteRequest{
		progress.WriteTooManyRows: func(f *fixture) []recordrelations.WriteRequest {
			var out []recordrelations.WriteRequest
			for i := range progress.MaxAuthorProgressRows {
				out = append(out, f.item(strconv.Itoa(i), "pending", nil))
			}
			return out
		},
		progress.WritePendingAfterOptional: func(f *fixture) []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.item("optional", "optional", int64(1))}
		},
		progress.WriteLabelInvalid: func(f *fixture) []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.item("  ", "pending", nil)}
		},
		progress.WriteItemUnknown: func(f *fixture) []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.check(999)}
		},
		progress.WriteCheckInvalid: func(f *fixture) []recordrelations.WriteRequest {
			return []recordrelations.WriteRequest{f.check(number(f, 0), set("expected", "perhaps"))}
		},
		progress.WriteStaleBasis: func(f *fixture) []recordrelations.WriteRequest {
			stale := f.remove(0)
			stale.Before["label"] = "another text"
			return []recordrelations.WriteRequest{stale}
		},
	} {
		t.Run(string(want), func(t *testing.T) {
			f := newFixture(t)
			f.must(f.item("kept", "pending", nil))
			before := f.snapshot()
			valid := f.item("must not stay", "pending", nil)
			between := recordrelations.WriteRequest{
				Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Op: recordrelations.RequestInsert, ID: "f",
				Values: map[string]any{"summary": "between"}, Settles: recordrelations.SettleCommit,
			}
			err := f.commit(append([]recordrelations.WriteRequest{valid, between}, refused(f)...)...)
			if reason(err) != string(want) {
				t.Fatalf("refused with %v, want %s", err, want)
			}
			if after := f.snapshot(); !slices.Equal(labels(after), labels(before)) || after.DocumentVersion() != before.DocumentVersion() {
				t.Fatalf("refused commit left %v", labels(after))
			}
			if left := f.bench.Effects(recordcommitstest.Findings, ""); len(left) != 0 {
				t.Fatalf("refused commit left findings %v", left)
			}
		})
	}
}

// A plan starts with something to do and belongs to a workflow run.
func TestAPlanNeedsAnOpenItemAndARun(t *testing.T) {
	f := newFixture(t)
	if err := f.commit(f.item("finished", "done", nil)); reason(err) != string(progress.WriteNoOpenItem) {
		t.Fatalf("a plan without an open item: %v", err)
	}
	_, err := f.bench.DB().ExecContext(t.Context(), `DELETE FROM workflow_runs WHERE session_id = ?`, session)
	testutil.FailErr(t, "end run", err)
	if err := f.commit(f.item("work", "pending", nil)); reason(err) != string(progress.WriteNoWorkflow) {
		t.Fatalf("a plan without a run: %v", err)
	}
}

// Statements of one commit are judged by what they leave together, in any order.
func TestAPlanCommitIsJudgedAsAWhole(t *testing.T) {
	f := newFixture(t)
	item := f.item("work", "pending", nil)
	between := recordrelations.WriteRequest{
		Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Op: recordrelations.RequestInsert, ID: "f",
		Values: map[string]any{"summary": "between"}, Settles: recordrelations.SettleCommit,
	}
	f.must(f.check(item.ID.(int64)), between, f.item("optional", "optional", nil), f.item("done before", "done", nil), item)
	if got := labels(f.snapshot()); len(got) != 3 || f.snapshot().Rows[slices.Index(got, "pending:work")].Verification == nil {
		t.Fatalf("plan %v", f.snapshot().Rows)
	}
}

// What changes the plan while a person decides leaves nothing of the approved
// commit behind.
func TestCompetingWritersRefuseAnApprovedCommitWhole(t *testing.T) {
	done := "done"
	for name, compete := range map[string]func(*fixture) error{
		"a host check": func(f *fixture) error {
			_, err := f.plans.Apply(f.t.Context(), session, progresstest.Edit{Update: []progresstest.Change{{ID: "p1", State: &done}}}, progresstest.Turn{})
			return err
		},
		"another commit": func(f *fixture) error { return f.commit(f.update(0, map[string]any{"label": "renamed"})) },
		"rewind":         func(f *fixture) error { return f.plans.Clear(f.t.Context(), session) },
		"another workflow run": func(f *fixture) error {
			_, err := f.bench.DB().ExecContext(f.t.Context(), `UPDATE workflow_runs SET status = 'complete', completed_at = created_at WHERE id = ?`, "run-"+session)
			if err != nil {
				return err
			}
			testdbseed.InsertWorkflowRun(f.t, f.bench.DB(), "run-next", session, testdbseed.DefaultProjectID)
			_, err = f.plans.BindRun(f.t.Context(), session, "run-next", false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.must(f.item("first", "pending", nil), f.item("second", "pending", nil))
			call, approved := f.propose(f.item("must not stay", "pending", nil), f.update(0, map[string]any{"state": "na"}))
			testutil.FailErr(t, "compete", compete(f))
			before := f.snapshot()
			if err := settle(t, call, approved); reason(err) != string(progress.WriteStaleBasis) {
				t.Fatalf("approved commit: %v", err)
			}
			if after := f.snapshot(); !after.Equal(before) {
				t.Fatalf("approved commit left %v, was %v", labels(after), labels(before))
			}
		})
	}
}

// A check replaces the one its author could see. It does not replace one that
// was declared after it was written.
func TestAReplacementCheckKnowsWhatItReplaces(t *testing.T) {
	f := newFixture(t)
	item := f.item("work", "pending", nil)
	id := item.ID.(int64)
	first := f.check(id)
	f.must(item, first)
	late := f.check(id)
	second := f.check(id)
	f.must(second)
	if err := f.commit(late); reason(err) != string(progress.WriteStaleBasis) {
		t.Fatalf("a check that did not know the current one: %v", err)
	}
	earlier := f.check(id)
	other := f.check(id)
	f.must(earlier)
	if err := f.commit(other); reason(err) != string(progress.WriteStaleBasis) {
		t.Fatalf("a later number that did not know the current one: %v", err)
	}
	inOne, last := f.check(id), f.check(id)
	f.must(inOne, last)
	_, checks, err := f.plans.Plan(t.Context(), session)
	testutil.FailErr(t, "read checks", err)
	var want []uint64
	for _, r := range []recordrelations.WriteRequest{first, second, earlier, inOne, last} {
		want = append(want, uint64(r.ID.(int64)))
	}
	if len(checks) != len(want) {
		t.Fatalf("checks %+v", checks)
	}
	for i, c := range checks {
		var next uint64
		if i+1 < len(want) {
			next = want[i+1]
		}
		if c.Record.CheckID != want[i] || c.SupersededBy != next {
			t.Errorf("check %d replaced by %d, want %d by %d", c.Record.CheckID, c.SupersededBy, want[i], next)
		}
	}
}

// A receipt decides a check that a row declared.
func TestAReceiptDecidesARowsCheck(t *testing.T) {
	f := newFixture(t)
	item := f.item("work", "pending", nil)
	f.must(item, f.check(item.ID.(int64)))
	record := f.snapshot().Rows[0].Verification
	if record.Decision.Status != api.VerificationDecisionUnverified || record.Objective.TurnID != f.turn {
		t.Fatalf("declared %+v", record)
	}
	_, err := f.plans.See(t.Context(), session, progress.Observed{Artifact: record.Objective.Artifact, Observation: progress.VerificationObservation{
		CheckID: record.CheckID, ReceiptID: "receipt", Objective: record.Objective, Method: progress.VerificationMethodTestSuite, Selector: "./...", Observed: "pass", Count: 3, Executed: true,
	}})
	testutil.FailErr(t, "observe", err)
	var readers recordrelations.Readers
	planrows.Bind(&readers, f.plans, session, func(_ context.Context, declared progress.VerificationArtifact) (progress.VerificationArtifact, bool, error) {
		return declared, true, nil
	})
	rows, _, err := readers.PlanChecks(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read plan_checks", err)
	if len(rows) != 1 || rows[0].Decision != api.VerificationDecisionVerified || rows[0].ReceiptId == nil || *rows[0].ReceiptId != "receipt" {
		t.Fatalf("plan_checks %+v", rows)
	}
}

// A number is given out once, whatever becomes of its row and of the plan.
func TestNumbersAreNeverGivenOutAgain(t *testing.T) {
	f := newFixture(t)
	items, checks := map[int64]bool{}, map[int64]bool{}
	take := func(after string) {
		t.Helper()
		item := f.item("work", "pending", nil)
		check := f.check(item.ID.(int64))
		if items[item.ID.(int64)] || checks[check.ID.(int64)] {
			t.Fatalf("a number came back after %s", after)
		}
		items[item.ID.(int64)], checks[check.ID.(int64)] = true, true
	}
	take("nothing")
	take("a statement that was rolled back")
	item := f.item("kept", "pending", nil)
	check := f.check(item.ID.(int64))
	items[item.ID.(int64)], checks[check.ID.(int64)] = true, true
	f.must(item, check)
	take("a commit")
	_, err := f.plans.Apply(t.Context(), session, progresstest.Edit{Replace: []progresstest.Item{{Label: "replaced"}}}, progresstest.Turn{ID: "turn-1"})
	testutil.FailErr(t, "replace the plan", err)
	n, err := progress.ItemNumber(f.snapshot().Rows[0].ID)
	testutil.FailErr(t, "item number", err)
	if items[int64(n)] {
		t.Fatal("the new plan took a number that was given out")
	}
	items[int64(n)] = true
	take("a replaced plan")
	testutil.FailErr(t, "clear", f.plans.Clear(t.Context(), session))
	take("a rewind")
	f.plans = progresstest.Over(f.bench.DB(), progress.NewSQLStore(f.bench.DB(), sessionstore.NewSQL(f.bench.DB())))
	take("a restart")
}

// Whatever step the host stops at, a commit's rows are all there once or not at
// all, and a commit that was reported is there.
func TestAPlanCommitIsAppliedOnce(t *testing.T) {
	steps := func(f *fixture) int {
		item := f.item("work", "pending", nil)
		f.bench.Faults.Arm(0, recordcommitstest.NoFault)
		f.must(item, f.check(item.ID.(int64)))
		return f.bench.Faults.Steps()
	}(newFixture(t))
	if steps == 0 {
		t.Fatal("a commit took no durable step")
	}
	for at := 1; at <= steps; at++ {
		for _, fault := range recordcommitstest.AllFaults() {
			t.Run(fmt.Sprintf("%s step %d", fault, at), func(t *testing.T) {
				f := newFixture(t)
				item := f.item("work", "pending", nil)
				check := f.check(item.ID.(int64))
				f.bench.Faults.Arm(at, fault)
				err := f.commit(item, check)
				f.bench.Open()
				testutil.FailErr(t, "recover", f.bench.Store.RecoverAll(t.Context()))
				rows := f.snapshot().Rows
				if len(rows) > 1 || len(rows) == 1 && rows[0].Verification == nil || err == nil && len(rows) != 1 {
					t.Fatalf("commit %v left %+v", err, rows)
				}
				messages, err := sessionstore.NewSQL(f.bench.DB()).GetMessages(t.Context(), session)
				testutil.FailErr(t, "read messages", err)
				if len(messages) != len(rows) {
					t.Fatalf("%d rows were told %d times", len(rows), len(messages))
				}
				if left := f.bench.Unsettled(); len(left) != 0 {
					t.Fatalf("unsettled %v", left)
				}
			})
		}
	}
}
