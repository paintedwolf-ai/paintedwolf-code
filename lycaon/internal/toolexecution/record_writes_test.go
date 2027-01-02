package toolexecution

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func recordCall(writes RecordWrites) (tools.ToolContext, *Records) {
	records := &Records{}
	writes.Store = &recordcommits.Store{}
	records.SetWrites(writes)
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}, records
}

// A call that changes the plan reports whether work moved on and whether an
// item was completed. Plan-only additions, renames, removals, and unchanged
// writes do not advance the work unless the call also did something else that
// counts. Rows of other relations advance work and say nothing about the plan.
func TestACommitTellsItsCallWhatItDidToThePlan(t *testing.T) {
	relations := []recordrelations.Name{recordrelations.Plan, recordrelations.PlanChecks, recordrelations.ResultAcknowledgements, recordrelations.SharedFindings}
	for outcome, want := range map[progress.WriteOutcome]struct {
		status              recordcommits.Status
		advanced, completed bool
	}{
		progress.WriteUnchanged:    {status: recordcommits.StatusUnchanged},
		progress.WriteAdded:        {status: recordcommits.StatusApplied},
		progress.WriteUpdated:      {status: recordcommits.StatusApplied},
		progress.WriteRemoved:      {status: recordcommits.StatusApplied},
		progress.WriteStateChanged: {status: recordcommits.StatusApplied, advanced: true},
		progress.WriteAccounted:    {status: recordcommits.StatusApplied, advanced: true},
		progress.WriteCompleted:    {status: recordcommits.StatusApplied, advanced: true, completed: true},
	} {
		for _, relation := range relations {
			tc, records := recordCall(RecordWrites{})
			changed := outcome != progress.WriteUnchanged
			records.requests(tc).Applied(recordcommits.Record{CommitOutcome: &recordcommits.Outcome{
				Status: want.status,
				Rows:   []recordcommits.RowResult{{Relation: relation, Changed: changed, Outcome: string(outcome)}},
			}})
			wantPlanAdvanced := want.advanced
			wantCompleted := want.completed
			wantAdvancesWork := want.advanced
			if relation == recordrelations.SharedFindings {
				wantPlanAdvanced, wantCompleted = false, false
				wantAdvancesWork = true
			}
			advanced := tc.Effects.Out.Facts.WorkflowAdvanced
			if got := advanced != nil && *advanced; got != wantPlanAdvanced {
				t.Errorf("%s %s: WorkflowAdvanced = %t, want %t", relation, outcome, got, wantPlanAdvanced)
			}
			if got := tc.Effects.Out.AdvancesWork(); got != wantAdvancesWork {
				t.Errorf("%s %s: AdvancesWork() = %t, want %t", relation, outcome, got, wantAdvancesWork)
			}
			if got := tc.Effects.Out.PlanItemCompleted(); got != wantCompleted {
				t.Errorf("%s %s: completed = %t, want %t", relation, outcome, got, wantCompleted)
			}
			if !wantAdvancesWork {
				tc.Effects.Out.NoteFilesChanged()
				if !tc.Effects.Out.AdvancesWork() {
					t.Errorf("%s %s with file change: AdvancesWork() = false, want true", relation, outcome)
				}
			}
		}
	}
}

// A row decides how the turn of its call goes on only once it is applied.
func TestOnlyAnAppliedRowDecidesTheTurn(t *testing.T) {
	requests := []recordrelations.WriteRequest{{Operation: "host_resources.insert", Turn: api.TurnEffectKindEnds}}
	rows := []recordcommits.RowResult{{Relation: recordrelations.HostResources, RowID: "row", JobID: "job", Changed: true}}
	for status, want := range map[recordcommits.Status]*tools.TurnEffect{
		recordcommits.StatusApplied:   {Kind: api.TurnEffectKindEnds, Operation: "host_resources.insert", RowID: "row", JobID: "job"},
		recordcommits.StatusUnchanged: nil,
		recordcommits.StatusRefused:   nil,
	} {
		tc, records := recordCall(RecordWrites{})
		records.requests(tc).Ended(recordcommits.Record{EndRequests: requests, EndOutcome: &recordcommits.Outcome{Status: status, Rows: rows}})
		if got := tc.Effects.Out.TurnEffect; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: turn effect = %+v, want %+v", status, got, want)
		}
	}
}

// The call names an operation once for each row that it changed, also from a
// stage of its program, and nothing for a row that stayed as it was.
func TestACallNamesTheOperationsItCarriedOut(t *testing.T) {
	requests := []recordrelations.WriteRequest{{Operation: "workers.insert"}, {Operation: "workers.insert"}, {Operation: "workers.stop"}}
	rows := []recordcommits.RowResult{{Changed: true}, {Changed: true}, {}}
	tc, records := recordCall(RecordWrites{})
	records.requests(tc).Applied(recordcommits.Record{CommitRequests: requests, CommitOutcome: &recordcommits.Outcome{Status: recordcommits.StatusApplied, Rows: rows}})
	var call tools.ToolInvocationOut
	call.MergeChild(t.Context(), tc.Effects.Out, tools.MergeStageFailed)
	if got, want := call.Operations(), []string{"workers.insert", "workers.insert"}; !slices.Equal(got, want) {
		t.Errorf("operations = %v, want %v", got, want)
	}
}

// A row's ID comes from the service that numbers its relation, for the session
// of the call. Every other relation gets a UUID.
func TestARowIsNumberedByTheServiceOfItsRelation(t *testing.T) {
	tc, records := recordCall(RecordWrites{Minters: map[recordrelations.Name]func(context.Context, string) (int64, error){
		recordrelations.Plan: func(_ context.Context, session string) (int64, error) { return int64(len(session)) + 6, nil },
	}})
	host := records.requests(tc)
	id, err := host.IDMinter(t.Context(), string(recordrelations.Plan), "id")
	testutil.FailErr(t, "number a plan row", err)
	if id != int64(7) {
		t.Errorf("a plan row is numbered %v", id)
	}
	id, err = host.IDMinter(t.Context(), string(recordrelations.SharedFindings), "id")
	testutil.FailErr(t, "number a finding", err)
	if text, _ := id.(string); uuid.Validate(text) != nil {
		t.Errorf("a finding is numbered %v", id)
	}
}

// Admission after a card intersects the current profile with the one that
// opened the command. Changing one operation does not revoke the others.
func TestRecordCommitRequiresBothLiveAndFrozenOperations(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	i := slices.IndexFunc(profiles, func(p sandbox.ToolProfile) bool { return p.ID == "coordinator" })
	if i < 0 {
		t.Fatal("missing coordinator profile")
	}
	live := profiles[i]
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{live} })
	r := &Records{}
	r.SetWrites(RecordWrites{Profiles: boundary, Rules: recordcommitstest.NoRules, Current: func(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) { return tc, nil }})
	c := recordCommit{r: r}
	c.tc.Identity.Agent, c.tc.Identity.SessionID = live.ID, "session"
	session := sandbox.WithSessionID(t.Context(), "session")
	ctx, err := boundary.WithToolProfileSnapshot(session, live.ID)
	testutil.FailErr(t, "pin profile", err)
	check := func(ctx context.Context, denied string) {
		t.Helper()
		for _, op := range []string{"workers.insert", "workers.stop", "workers.results_ahead"} {
			_, err := c.admit(ctx, []recordrelations.WriteRequest{{Relation: recordrelations.Workers, Operation: op}})
			if op != denied {
				testutil.FailErr(t, op, err)
				continue
			}
			var refused *recordrelations.RequestInvalidError
			if !errors.As(err, &refused) || refused.Reason != string(recordrelations.ReasonOperationDenied) {
				t.Fatalf("%s: %v", op, err)
			}
		}
	}
	check(ctx, "")
	for _, op := range []string{"workers.insert", "workers.stop", "workers.results_ahead"} {
		live.DenyRecordWriteOperations = []string{op}
		check(ctx, op)
		narrowed, err := boundary.WithToolProfileSnapshot(session, live.ID)
		testutil.FailErr(t, "pin narrower profile", err)
		live.DenyRecordWriteOperations = nil
		check(narrowed, op)
		check(ctx, "")
	}
}

type stubReservationOutcomeService struct{}

func (stubReservationOutcomeService) Act(recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: map[string]any{}}, nil
}

func (stubReservationOutcomeService) Validate(context.Context, *sql.Tx, recordcommits.Commit, recordcommits.Owed, []recordrelations.WriteRequest) error {
	return nil
}

func (stubReservationOutcomeService) Apply(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	rows := make([]recordcommits.RowResult, 0, len(requests))
	for _, req := range requests {
		path, _ := req.Values["path"].(string)
		switch path {
		case "src/a.go":
			rows = append(rows, recordcommits.RowResult{Relation: req.Relation, RowID: path, Changed: false, Outcome: "blocked"})
		case "./src/c.go":
			rows = append(rows, recordcommits.RowResult{Relation: req.Relation, RowID: "src/c.go", Changed: true, Outcome: "reserved_normalized"})
		default:
			rows = append(rows, recordcommits.RowResult{Relation: req.Relation, RowID: path, Changed: true, Outcome: "reserved"})
		}
	}
	return rows, nil
}

func openOutcomeTestStore(t *testing.T) (*db.Store, *recordcommits.Store, string) {
	t.Helper()
	rawDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "outcome.db"))
	testdbseed.InsertSession(t, rawDB, "s", testdbseed.DefaultProjectID)
	store := recordcommits.New(rawDB, db.New(rawDB), recordcommits.Options{})
	rel, ok := recordrelations.Lookup(string(recordrelations.PathReservations))
	if !ok {
		t.Fatal("path_reservations relation not found")
	}
	for _, op := range rel.Write.Operations {
		if !store.Serves(op.Service) {
			testutil.FailErr(t, "bind "+op.Service, store.Bind(op.Service, stubReservationOutcomeService{}))
		}
	}
	return rawDB, store, rel.Write.Operations[0].Service
}

func TestRecordsEndDeliversOutcomeNoticesAndLeavesNoStoreState(t *testing.T) {
	_, store, service := openOutcomeTestStore(t)

	// 1. Writing call with Effects.Out receives commit-settled AND end-settled notices.
	t.Run("commit_and_end_settled", func(t *testing.T) {
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-outcome-1"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		var records Records
		records.SetWrites(RecordWrites{Store: store})
		host := records.requests(tc)

		call := store.Begin("s", "call-outcome-1", "worker")
		call.OnEnd(host.OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Settles: recordrelations.SettleInvocationEnd, Values: map[string]any{"path": "./src/c.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-1", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)
		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		got := out.Facts.RecordOutcomeNotices
		want := []guidance.RecordOutcomeNotice{
			{Relation: recordrelations.PathReservations, RowID: "src/a.go", Outcome: "blocked"},
			{Relation: recordrelations.PathReservations, RowID: "src/c.go", Outcome: "reserved_normalized"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("collected outcome notices = %#v, want %#v", got, want)
		}
		if out.Facts.RecordOutcomesUnknown {
			t.Fatalf("unexpected RecordOutcomesUnknown on clean read")
		}
		if store.LiveCalls() != 0 {
			t.Fatalf("store.LiveCalls() = %d after End, want 0", store.LiveCalls())
		}
	})

	// 2. Writing call WITHOUT Effects.Out leaves nothing behind in the store.
	t.Run("no_effects_out_leaves_no_state", func(t *testing.T) {
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-no-out"},
		}
		var records Records
		records.SetWrites(RecordWrites{Store: store})
		host := records.requests(tc)

		call := store.Begin("s", "call-no-out", "worker")
		call.OnEnd(host.OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-no-out", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)
		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		if store.LiveCalls() != 0 {
			t.Fatalf("store.LiveCalls() = %d after End without Effects.Out, want 0", store.LiveCalls())
		}
	})
}

func TestRecordsCollectOutcomeNoticesUnknownOnCorruptOutcomeAndFailingQuery(t *testing.T) {
	// 1. Mixed insert whose stored commit_outcome is unreadable: surfaces
	//    RecordOutcomesUnknown once, naming path_reservations.
	t.Run("unreadable_outcome", func(t *testing.T) {
		rawDB, store, service := openOutcomeTestStore(t)
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-corrupt"},
			Effects:  tools.InvocationEffects{Out: out},
		}
		var records Records
		records.SetWrites(RecordWrites{Store: store})
		host := records.requests(tc)

		call := store.Begin("s", "call-corrupt", "worker")
		call.OnEnd(host.OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/b.go"}},
		}
		prop, err := call.Propose(t.Context(), "op-corrupt", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = call.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)

		// Corrupt the stored commit_outcome JSON shape (valid JSON for SQLite's
		// CHECK constraint, undecodable into recordcommits.Outcome) before End.
		_, err = rawDB.ExecContext(t.Context(), `UPDATE record_commits SET commit_outcome = '{"rows":"not-an-array"}' WHERE tool_call_id = ?`, "call-corrupt")
		testutil.FailErr(t, "corrupt commit_outcome", err)

		_, err = call.End(t.Context())
		testutil.FailErr(t, "end", err)

		if !out.Facts.RecordOutcomesUnknown {
			t.Fatal("expected RecordOutcomesUnknown for corrupt commit_outcome")
		}
		if !slices.Equal(out.Facts.RecordOutcomeUnknownRelations, []recordrelations.Name{recordrelations.PathReservations}) {
			t.Fatalf("unknown relations = %#v, want [%s]", out.Facts.RecordOutcomeUnknownRelations, recordrelations.PathReservations)
		}
		rendered := guidance.RenderRecordOutcomeUnknown(out.Facts)
		if rendered == "" || rendered != string(recordrelations.PathReservations)+": "+recordrelations.OutcomeNoticesUnknown {
			t.Fatalf("rendered unknown notice = %q", rendered)
		}
	})

	// 2. Failing query (closed DB):
	//    - writing call surfaces RecordOutcomesUnknown once;
	//    - non-writing call says nothing.
	t.Run("failing_query_writing_vs_non_writing", func(t *testing.T) {
		rawDB, store, service := openOutcomeTestStore(t)
		var records Records
		records.SetWrites(RecordWrites{Store: store})

		writeOut := &tools.ToolInvocationOut{}
		writeTC := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-write-fail-query"},
			Effects:  tools.InvocationEffects{Out: writeOut},
		}
		writeCall := store.Begin("s", "call-write-fail-query", "worker")
		writeCall.OnEnd(records.requests(writeTC).OnOutcomeNotices)
		reqs := []recordrelations.WriteRequest{
			{Relation: recordrelations.PathReservations, Service: service, Op: recordrelations.RequestInsert, Operation: "path_reservations.reserve", Values: map[string]any{"path": "src/a.go"}},
		}
		prop, err := writeCall.Propose(t.Context(), "op-fail-query", reqs, recordcommits.Admission{})
		testutil.FailErr(t, "propose", err)
		_, err = writeCall.Commit(t.Context(), prop)
		testutil.FailErr(t, "commit", err)

		nonWriteOut := &tools.ToolInvocationOut{}
		nonWriteTC := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s", ToolCallID: "call-no-writes"},
			Effects:  tools.InvocationEffects{Out: nonWriteOut},
		}
		nonWriteCall := store.Begin("s", "call-no-writes", "worker")
		nonWriteCall.OnEnd(records.requests(nonWriteTC).OnOutcomeNotices)

		// Close DB so ListRecordCommitsForCall fails at End.
		testutil.FailErr(t, "close db", rawDB.Close())

		// Non-writing call: says nothing even though DB is closed.
		_, err = nonWriteCall.End(t.Context())
		testutil.FailErr(t, "end non-writing call", err)
		if nonWriteOut.Facts.RecordOutcomesUnknown || len(nonWriteOut.Facts.RecordOutcomeNotices) != 0 {
			t.Fatalf("non-writing call with failing DB raised facts: %+v", nonWriteOut.Facts)
		}

		// Writing call: surfaces RecordOutcomesUnknown once.
		_, _ = writeCall.End(t.Context())
		if !writeOut.Facts.RecordOutcomesUnknown {
			t.Fatal("writing call with failing DB did not set RecordOutcomesUnknown")
		}
		rendered := guidance.RenderRecordOutcomeUnknown(writeOut.Facts)
		if rendered != recordrelations.OutcomeNoticesUnknown {
			t.Fatalf("rendered unknown notice = %q, want %q", rendered, recordrelations.OutcomeNoticesUnknown)
		}
		if store.LiveCalls() != 0 {
			t.Fatalf("store.LiveCalls() = %d after End, want 0", store.LiveCalls())
		}
	})
}

// Every declared operation of every relation goes past the rules of the posture,
// the workflow and the project with its own name and values, whatever its
// approval says. Where the rules cannot be asked, no row is written.
func TestTheRulesAreAskedAboutEveryDeclaredOperation(t *testing.T) {
	asked := 0
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			asked++
			request := recordrelations.WriteRequest{
				Relation: relation.Name, Operation: op.ID, Position: 3,
				Before: map[string]any{"kept": "before", "changed": "before"}, Values: map[string]any{"changed": "after"},
			}
			r := &Records{}
			c := recordCommit{r: r}
			c.tc.Identity.SessionID = "session"
			if err := c.askRules(t.Context(), request); !errors.Is(err, toolpolicy.ErrRulesUnavailable) {
				t.Fatalf("%s without rules: %v", op.ID, err)
			}
			r.SetWrites(RecordWrites{Rules: func(_ context.Context, session string, judged recordrelations.WriteOperation, row map[string]any) error {
				if session != "session" || judged.ID != op.ID || row["kept"] != "before" || row["changed"] != "after" {
					t.Errorf("%s judged as %s in %q with %v", op.ID, judged.ID, session, row)
				}
				return &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied, Data: map[string]any{"reason": "house"}}
			}})
			var refused *recordrelations.RequestRefusedError
			if err := c.askRules(t.Context(), request); !errors.As(err, &refused) || refused.Code != policycode.ApprovalRuleDenied ||
				refused.Relation != relation.Name || refused.Position != 3 || refused.Data["reason"] != "house" {
				t.Errorf("%s refused by a rule: %v", op.ID, err)
			}
		}
	}
	if asked == 0 {
		t.Fatal("no relation can be written")
	}
}

// One refused row refuses its whole commit before any service prepares a row and
// before a person is asked.
func TestARuleRefusesAWholeCommitBeforeAnythingElse(t *testing.T) {
	bench := recordcommitstest.New(t, "session")
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
		ID: "fixture", Records: []recordrelations.Kind{"session", "root", "coordination", "sandbox"}, RecordWriteOperations: recordcommitstest.Operations(),
	}})
	r := &Records{}
	judged := 0
	r.SetWrites(RecordWrites{
		Store: bench.Store, Relations: recordcommitstest.Relations(), Profiles: boundary,
		Current: func(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) { return tc, nil },
		Rules: func(context.Context, string, recordrelations.WriteOperation, map[string]any) error {
			if judged++; judged == 2 {
				return &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied}
			}
			return nil
		},
		Preparers: map[string]func(tools.ToolContext) recordcommits.Preparer{recordcommitstest.Findings: func(tools.ToolContext) recordcommits.Preparer {
			t.Error("a service prepared a row of a refused commit")
			return nil
		}},
	})
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session", Agent: "fixture"}}
	admission := r.requests(tc).Admission()
	admission.Approve = func(context.Context, []recordrelations.WriteRequest, recordcommits.Answered) error {
		t.Error("a person was asked about a refused commit")
		return nil
	}
	call := bench.Store.Begin("session", "call", "session")
	var rows []recordrelations.WriteRequest
	for _, name := range []string{"one", "two"} {
		rows = append(rows, recordrelations.WriteRequest{
			Relation: recordrelations.SharedFindings, Service: recordcommitstest.Findings, Operation: "shared_findings.insert", Op: recordrelations.RequestInsert,
			Columns: []string{"summary"}, Values: map[string]any{"finding_id": name, "summary": name}, ID: name, Settles: recordrelations.SettleCommit,
		})
	}
	_, err := call.Propose(sandbox.WithSessionID(t.Context(), "session"), "rows", rows, admission)
	var refused *recordrelations.RequestRefusedError
	if !errors.As(err, &refused) || refused.Position != 2 || judged != 2 {
		t.Fatalf("judged %d rows: %v", judged, err)
	}
}
