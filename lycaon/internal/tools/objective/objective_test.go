package objective

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestValidateCommandObjectiveArgs(t *testing.T) {
	if id, ok, err := ValidateCommandArgs(map[string]any{"command": "echo hi"}); err != nil || ok || id != "" {
		t.Fatalf("absent objective_id should pass: id=%q ok=%v err=%v", id, ok, err)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"missing verification flag", map[string]any{"command": "tox -e full", "objective_id": "p1"}},
		{"verification false", map[string]any{"command": "tox -e full", "objective_id": "p1", "verification": false}},
		{"invalid pattern", map[string]any{"command": "tox -e full", "objective_id": "p0", "verification": true}},
		{"terminal capture", map[string]any{"command": "tox -e full", "objective_id": "p1", "verification": true, "terminal_capture": map[string]any{}}},
		{"snapshot capture", map[string]any{"command": "tox -e full", "objective_id": "p1", "verification": true, "snapshot_capture": map[string]any{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ValidateCommandArgs(tc.args)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || !reject.BeforeEffect {
				t.Fatalf("expected BeforeEffect ToolReject, got %v", err)
			}
		})
	}
	id, ok, err := ValidateCommandArgs(map[string]any{"command": "tox -e full", "objective_id": "p2", "verification": true})
	if err != nil || !ok || id != "p2" {
		t.Fatalf("valid objective_id rejected: id=%q ok=%v err=%v", id, ok, err)
	}
}

func TestResolveObjectiveAndClassifyDisposition(t *testing.T) {
	db := testdbfixture.Open(t, "objective-binding.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Run full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": "tox -e full", "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare mutation", err)
	added, err := store.Apply(t.Context(), "sess-1", mutation, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply mutation", err)
	objID := added.AddedItemIDs[0]

	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.RootSessionID = "sess-1"
	tc.Identity.ToolCallID = "call-1"
	tc.Turn.UserIntentID = "turn-1"

	resolved, err := Resolve(t.Context(), store, tc, "command", objID)
	testutil.FailErr(t, "resolve valid objective", err)
	if resolved.Objective.ItemID != objID || resolved.Objective.Predicate.Checker != textfile.StringSHA256("tox -e full") {
		t.Fatalf("unexpected resolved objective: %+v", resolved)
	}
	if got := ClassifyRunDisposition(resolved.Objective, "tox -e full"); got != "exact" {
		t.Fatalf("exact checker classified as %q", got)
	}
	if got := ClassifyRunDisposition(resolved.Objective, "tox -e unit_docker"); got != "related" {
		t.Fatalf("variant checker classified as %q", got)
	}
	if got := ClassifyRunDisposition(resolved.Objective, "tox -e full | tail -n 15"); got != "related" {
		t.Fatalf("filtered pipeline classified as %q", got)
	}

	wrongTurn := tc
	wrongTurn.Turn.UserIntentID = "turn-2"
	if _, err := Resolve(t.Context(), store, wrongTurn, "command", objID); toolrejection.AsToolReject(err) == nil || !toolrejection.AsToolReject(err).BeforeEffect {
		t.Fatalf("wrong turn should reject BeforeEffect, got %v", err)
	}
	wrongSess := tc
	wrongSess.Identity.RootSessionID = "other-root"
	if _, err := Resolve(t.Context(), store, wrongSess, "command", objID); toolrejection.AsToolReject(err) == nil || !toolrejection.AsToolReject(err).BeforeEffect {
		t.Fatalf("wrong session should reject BeforeEffect, got %v", err)
	}
	if _, err := Resolve(t.Context(), store, tc, "command", "p99"); toolrejection.AsToolReject(err) == nil || !toolrejection.AsToolReject(err).BeforeEffect {
		t.Fatalf("missing objective should reject BeforeEffect, got %v", err)
	}
}

func TestPreSpawnRefusalPreservesEarlierFailureAndSettlementIsIdempotent(t *testing.T) {
	db := testdbfixture.Open(t, "settlement-idempotent.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)
	bindings := recorder.VerificationBindings()

	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Run full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": "tox -e full", "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare mutation", err)
	added, err := store.Apply(t.Context(), "sess-1", mutation, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply mutation", err)
	obj := added.Snapshot.Rows[0].Verification.Objective

	failObs := progress.VerificationObservation{
		ReceiptID: "child-fail-1", Objective: obj, Method: "child_exit",
		Selector: "full", Observed: "255", Executed: true,
	}
	failedSnap, err := store.Apply(t.Context(), "sess-1", progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: obj.Artifact, Observation: &failObs,
	})
	testutil.FailErr(t, "record initial failure", err)
	if failedSnap.Snapshot.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatalf("expected failed decision, got %+v", failedSnap.Snapshot.Rows[0].Verification.Decision)
	}

	settler := Settler{Recorder: recorder, ProgressStore: store}
	binding := invocation.ProgramObjectiveBinding{
		SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call-blocked-1", ToolName: "command",
		RunDisposition: "exact", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.RootSessionID = "sess-1"
	tc.Identity.ToolCallID = "call-blocked-1"
	tc.Turn.UserIntentID = "turn-1"

	testutil.FailErr(t, "record pre-spawn refusal", settler.RecordPreSpawnRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"))
	testutil.FailErr(t, "repeat pre-spawn refusal", settler.RecordPreSpawnRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"))

	reloaded, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress", err)
	v := reloaded.Rows[0].Verification
	if v.Decision.Status != "failed" {
		t.Fatalf("pre-spawn refusal overwrote earlier failed decision: %+v", v.Decision)
	}
	if len(v.History) != 2 || v.History[1].Observation.RefusalCode != "CAPABILITY_REFUSED" || v.History[1].Decision.Reason != "blocked" {
		t.Fatalf("expected 2 history attempts (failed + blocked), got %+v", v.History)
	}
	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 1 || settlements[0].ExecutionState != "unstarted" || settlements[0].ObservedVerdict != "" || settlements[0].RefusalCode != "CAPABILITY_REFUSED" || settlements[0].ObjectiveDecision != "" {
		t.Fatalf("expected 1 idempotent unstarted settlement with empty objective decision, got %+v", settlements)
	}
}

func TestExactSettlementDoesNotInheritEarlierFailedDecision(t *testing.T) {
	storeDB := testdbfixture.Open(t, "settlement-attempt-decision.db")
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(storeDB)
	recorder := invocation.NewSQLRecorder(storeDB)
	bindings := recorder.VerificationBindings()

	const checkerSrc = "tox -e full"
	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Run full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": checkerSrc, "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare mutation", err)
	added, err := store.Apply(t.Context(), "sess-1", mutation, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply mutation", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt

	failObs := progress.VerificationObservation{
		ReceiptID: "child-fail-1", Objective: obj, Method: "child_exit",
		Selector: "full", Observed: "255", Executed: true,
	}
	failedSnap, err := store.Apply(t.Context(), "sess-1", progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: obj.Artifact, Observation: &failObs,
	})
	testutil.FailErr(t, "record initial failure", err)
	if failedSnap.Snapshot.Rows[0].Verification.Decision.Status != "failed" {
		t.Fatalf("expected failed decision, got %+v", failedSnap.Snapshot.Rows[0].Verification.Decision)
	}

	// A later exact attempt whose current source identity is unavailable evaluates to
	// unverified; progress preserves the earlier failed decision for child-fail-1, so
	// this attempt's settlement must record an empty ObjectiveDecision.
	seedMatchedChildForTest(t, storeDB, declared, checkerSrc, "prog-unverified", "rec-unverified", "call-unverified", "child-unverified")
	settler := Settler{Recorder: recorder, ProgressStore: store}
	binding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-unverified", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-unverified", ToolName: "command",
		RunDisposition: "exact", Objective: obj, DeclaredAt: declared,
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.ToolCallID = "call-unverified"
	tc.Turn.UserIntentID = "turn-1"
	tc.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-unverified", ProgramID: "prog-unverified", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: "rev-1", SourceRootDigest: "root-digest", UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "settle unverified attempt", settler.SettleProgram(t.Context(), &binding, checkerSrc, tc, TerminalOutcome{ProgramID: "prog-unverified", State: "completed", Status: 0}))

	reloaded, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress", err)
	if reloaded.Rows[0].Verification.Decision.Status != "failed" || reloaded.Rows[0].Verification.Decision.ReceiptID != "child-fail-1" {
		t.Fatalf("expected earlier failed decision preserved for child-fail-1, got %+v", reloaded.Rows[0].Verification.Decision)
	}
	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 1 || settlements[0].ChildReceiptID != "child-unverified" || settlements[0].ObjectiveDecision != "" {
		t.Fatalf("expected settlement for child-unverified with empty objective decision, got %+v", settlements)
	}
}

func TestSettlementScreensSecretsBeforePersistence(t *testing.T) {
	db := testdbfixture.Open(t, "settlement-screening.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)
	bindings := recorder.VerificationBindings()

	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Check API"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": "curl https://user:topsecretpass@example.com", "selector": "api", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare mutation", err)
	added, err := store.Apply(t.Context(), "sess-1", mutation, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply mutation", err)
	obj := added.Snapshot.Rows[0].Verification.Objective

	settler := Settler{Recorder: recorder, ProgressStore: store}
	binding := invocation.ProgramObjectiveBinding{
		SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call-secret-refused", ToolName: "command",
		RunDisposition: "related", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.RootSessionID = "sess-1"
	tc.Identity.ToolCallID = "call-secret-refused"
	tc.Turn.UserIntentID = "turn-1"

	const rawSecret = "ghp_1234567890abcdef1234567890abcdef1234"
	const rawURLPass = "topsecretpass"
	cmd := "curl -H 'Authorization: Bearer " + rawSecret + "' https://user:" + rawURLPass + "@example.com/test"
	testutil.FailErr(t, "record refused command", settler.RecordPreSpawnRefusal(t.Context(), binding, cmd, tc, "CAPABILITY_REFUSED"))

	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 1 {
		t.Fatalf("expected 1 settlement, got %d", len(settlements))
	}
	if strings.Contains(settlements[0].DisplayName, rawSecret) || strings.Contains(settlements[0].DisplayName, rawURLPass) {
		t.Fatalf("unscreened secret persisted in display_name: %q", settlements[0].DisplayName)
	}
}

func seedMatchedChildForTest(
	t *testing.T,
	storeDB db.Handle,
	declared time.Time,
	checkerSrc, programID, receiptID, toolCallID, childID string,
) {
	t.Helper()
	now := declared.Add(time.Second).UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256(checkerSrc)
	_, err := storeDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?), ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed entries", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'verify', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed messages", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES (?, ?, 'sess-1', 'asst-1', ?, 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
		receiptID, testdbseed.DefaultProjectID, toolCallID, now)
	testutil.FailErr(t, "seed receipt", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, started_at, settled_at)
		VALUES (?, ?, ?, 1, 'cat', 'submitted', ?, 'output:src', 1, 'output:src', 1, 'completed', 0, ?, ?)`,
		programID, receiptID, "root-"+programID, srcHash, now, now)
	testutil.FailErr(t, "seed program", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_sources (program_id, source_unit_id, source_id, revision, representation, sha256, start_byte, end_byte, detail_ref)
		VALUES (?, 'submitted', 'submitted', ?, 'utf8-no-bom', ?, 0, ?, 'output:src')`,
		programID, srcHash, srcHash, len(checkerSrc))
	testutil.FailErr(t, "seed source", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_nodes (program_id, node_id, source_unit_id, start_byte, end_byte, line, column_number, state)
		VALUES (?, 'node-1', 'submitted', 0, ?, 1, 1, 'reached')`,
		programID, len(checkerSrc))
	testutil.FailErr(t, "seed node", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_definitions (program_id, definition_digest, operation_id, owner, lifecycle, definition_json)
		VALUES (?, 'def-1', 'command', 'processes', 'durable_job', '{}')`, programID)
	testutil.FailErr(t, "seed definition", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_executions (id, program_id, node_id, ordinal, parent_execution_id, actor_id, scope_json, operation_id, definition_digest, arguments_representation, arguments_digest, arguments_ref, canonical, state, owner, lifecycle, owner_invoked, status_code, complete, publication_eligible, effect_certainty, started_at, settled_at)
		VALUES (?, ?, 'node-1', 1, ?, 'actor-1', '{}', 'command', 'def-1', 'operation_arguments_v1', 'arg-1', 'ref-1', ?, 'completed', 'processes', 'durable_job', 1, 0, 1, 1, 'completed', ?, ?)`,
		childID, programID, "root-"+programID, checkerSrc, now, now)
	testutil.FailErr(t, "seed matched child execution", err)
}

func TestSettlementCrossIntentAndMissingCurrentIdentityFailClosed(t *testing.T) {
	storeDB := testdbfixture.Open(t, "settlement-cross-intent.db")
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(storeDB)
	recorder := invocation.NewSQLRecorder(storeDB)
	bindings := recorder.VerificationBindings()
	settler := Settler{Recorder: recorder, ProgressStore: store}

	workspace := t.TempDir()
	ledger := sourceledger.New(storeDB, t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
	liveRev, liveRoot := sourceledger.VerificationState(t.Context(), ledger.Inventory, workspace)
	if liveRev == "" || liveRoot == "" {
		t.Fatal("expected live source identity from workspace")
	}

	const checkerSrc = "tox -e full"
	addLiveObjective := func(label string) (progress.VerificationObjective, time.Time, int) {
		t.Helper()
		mut, err := progress.PrepareMutation(map[string]any{
			"add": []any{map[string]any{"label": label}},
			"objective": map[string]any{
				"artifact":  map[string]any{"kind": "source_tree", "identity": liveRoot, "version": liveRev},
				"predicate": map[string]any{"kind": "exit_status", "checker": checkerSrc, "selector": "full", "expected": "0"},
			},
		})
		testutil.FailErr(t, "prepare live objective "+label, err)
		added, err := store.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
		testutil.FailErr(t, "apply live objective "+label, err)
		idx := len(added.Snapshot.Rows) - 1
		return added.Snapshot.Rows[idx].Verification.Objective, added.Snapshot.Rows[idx].Verification.DeclaredAt, idx
	}

	// (a) Positive control: live matching source identity and matching intent certifies verified.
	posObj, posDeclared, posIdx := addLiveObjective("Run live positive gate")
	seedMatchedChildForTest(t, storeDB, posDeclared, checkerSrc, "prog-pos", "rec-pos", "call-pos", "child-pos")
	posBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-pos", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-pos", ToolName: "command",
		RunDisposition: "exact", Objective: posObj, DeclaredAt: posDeclared,
	}
	var posTC tools.ToolContext
	posTC.Identity.SessionID = "sess-1"
	posTC.Identity.ToolCallID = "call-pos"
	posTC.Turn.UserIntentID = "turn-1"
	posTC.Source.WorkerBranchRoot = workspace
	posTC.Source.Observations = ledger.Inventory
	posTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-pos", ProgramID: "prog-pos", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "settle positive control run", settler.SettleProgram(t.Context(), &posBinding, checkerSrc, posTC, TerminalOutcome{ProgramID: "prog-pos", State: "completed", Status: 0}))
	snapPos, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after positive control", err)
	if snapPos.Rows[posIdx].Verification.Decision.Status != "verified" || snapPos.Rows[posIdx].Verification.Decision.ReceiptID != "child-pos" {
		t.Fatalf("positive control failed to certify verified: %+v", snapPos.Rows[posIdx].Verification.Decision)
	}

	// (b) Cross-intent: independent copy of the live positive fixture varying only sourceRun.UserIntentID.
	crossObj, crossDeclared, crossIdx := addLiveObjective("Run live cross-intent gate")
	seedMatchedChildForTest(t, storeDB, crossDeclared, checkerSrc, "prog-cross", "rec-cross", "call-cross", "child-cross")
	crossBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-cross", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-cross", ToolName: "command",
		RunDisposition: "exact", Objective: crossObj, DeclaredAt: crossDeclared,
	}
	crossTC := posTC
	crossTC.Identity.ToolCallID = "call-cross"
	crossTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-cross", ProgramID: "prog-cross", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-other",
		},
	}
	testutil.FailErr(t, "settle cross-intent run", settler.SettleProgram(t.Context(), &crossBinding, checkerSrc, crossTC, TerminalOutcome{ProgramID: "prog-cross", State: "completed", Status: 0}))
	snapCross, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after cross-intent", err)
	if snapCross.Rows[crossIdx].Verification.Decision.Status != "unverified" || len(snapCross.Rows[crossIdx].Verification.History) != 0 {
		t.Fatalf("cross-intent delivery mutated target objective: %+v", snapCross.Rows[crossIdx].Verification)
	}

	// (c) Fail closed when current source identity is unavailable (tc.Source.Observations == nil).
	fcObj, fcDeclared, fcIdx := addLiveObjective("Run live fail-closed gate")
	seedMatchedChildForTest(t, storeDB, fcDeclared, checkerSrc, "prog-failclosed", "rec-fc", "call-fc", "child-fc")
	fcBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-failclosed", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-fc", ToolName: "command",
		RunDisposition: "exact", Objective: fcObj, DeclaredAt: fcDeclared,
	}
	fcTC := posTC
	fcTC.Identity.ToolCallID = "call-fc"
	fcTC.Source.Observations = nil
	fcTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-fc", ProgramID: "prog-failclosed", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "settle fail-closed run", settler.SettleProgram(t.Context(), &fcBinding, checkerSrc, fcTC, TerminalOutcome{ProgramID: "prog-failclosed", State: "completed", Status: 0}))
	snapFC, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after fail-closed", err)
	if snapFC.Rows[fcIdx].Verification.Decision.Status != "unverified" || snapFC.Rows[fcIdx].Verification.Decision.Reason != "unavailable_or_stale_subject" {
		t.Fatalf("missing current source identity did not fail closed: %+v", snapFC.Rows[fcIdx].Verification.Decision)
	}

	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	var foundPos, foundCross bool
	for _, s := range settlements {
		if s.ProgramID == "prog-pos" && s.TurnID == "turn-1" && s.ChildReceiptID == "child-pos" && s.AssertionSatisfied != nil && *s.AssertionSatisfied && s.ObjectiveDecision == "verified" {
			foundPos = true
		}
		if s.ProgramID == "prog-cross" {
			if s.TurnID != "turn-other" || s.ChildReceiptID != "" || s.AssertionSatisfied != nil || s.ObjectiveDecision != "" {
				t.Fatalf("cross-intent settlement must attribute originating turn without certifying objective: %+v", s)
			}
			foundCross = true
		}
	}
	if !foundPos {
		t.Fatalf("positive control settlement missing expected child_receipt_id/assertion_satisfied: %+v", settlements)
	}
	if !foundCross {
		t.Fatalf("cross-intent settlement missing: %+v", settlements)
	}
}

func TestSettlementProvisionalAndAuthoritativeOrdering(t *testing.T) {
	storeDB := testdbfixture.Open(t, "settlement-ordering.db")
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(storeDB)
	recorder := invocation.NewSQLRecorder(storeDB)
	bindings := recorder.VerificationBindings()
	settler := Settler{Recorder: recorder, ProgressStore: store}

	workspace := t.TempDir()
	ledger := sourceledger.New(storeDB, t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source snapshot store", ledger.Snapshots.Close()) })
	liveRev, liveRoot := sourceledger.VerificationState(t.Context(), ledger.Inventory, workspace)

	const checkerSrc = "tox -e full"
	mut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Run live full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": liveRoot, "version": liveRev},
			"predicate": map[string]any{"kind": "exit_status", "checker": checkerSrc, "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare live objective", err)
	added, err := store.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply live objective", err)
	liveObj := added.Snapshot.Rows[0].Verification.Objective
	liveDeclared := added.Snapshot.Rows[0].Verification.DeclaredAt

	// (a) Provisional reconciled row replaced by authoritative settlement.
	seedMatchedChildForTest(t, storeDB, liveDeclared, checkerSrc, "prog-interleave", "rec-interleave", "call-interleave", "child-interleave")
	interleaveBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-interleave", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-interleave", ToolName: "command",
		RunDisposition: "exact", DisplayName: checkerSrc,
		Objective: liveObj, DeclaredAt: liveDeclared, AdmittedAt: liveDeclared.Add(time.Second),
	}
	testutil.FailErr(t, "record interleave binding", bindings.RecordProgramObjective(t.Context(), interleaveBinding))
	testutil.FailErr(t, "reconcile in gap", verification.ReconcileTerminalObjectives(t.Context(), "sess-1", bindings, store))

	gapSettlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list gap settlements", err)
	var sawProvisional bool
	for _, s := range gapSettlements {
		if s.ProgramID == "prog-interleave" {
			if s.TerminalOccurrenceID != "reconciled:prog-interleave" || s.ObservedVerdict != "unverifiable" || s.AssertionSatisfied != nil || s.ObjectiveDecision != "" {
				t.Fatalf("provisional row should be honest unverifiable without copied decision: %+v", s)
			}
			sawProvisional = true
		}
	}
	if !sawProvisional {
		t.Fatalf("expected provisional reconciled row in gap, got %+v", gapSettlements)
	}

	var interleaveTC tools.ToolContext
	interleaveTC.Identity.SessionID = "sess-1"
	interleaveTC.Identity.ToolCallID = "call-interleave"
	interleaveTC.Turn.UserIntentID = "turn-1"
	interleaveTC.Source.WorkerBranchRoot = workspace
	interleaveTC.Source.Observations = ledger.Inventory
	interleaveTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-interleave", ProgramID: "prog-interleave", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "authoritative settle after gap", settler.SettleProgram(t.Context(), &interleaveBinding, checkerSrc, interleaveTC, TerminalOutcome{ProgramID: "prog-interleave", State: "completed", Status: 0}))

	afterSettlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after authoritative", err)
	interleaveCount := 0
	for _, s := range afterSettlements {
		if s.ProgramID == "prog-interleave" {
			interleaveCount++
			if s.TerminalOccurrenceID != TerminalOccurrenceKey("prog-interleave") || s.ChildReceiptID != "child-interleave" || s.AssertionSatisfied == nil || !*s.AssertionSatisfied || s.ObjectiveDecision != "verified" {
				t.Fatalf("authoritative settlement did not replace provisional row cleanly: %+v", s)
			}
		}
	}
	if interleaveCount != 1 {
		t.Fatalf("expected exactly 1 settlement row for prog-interleave after replacement, got %d", interleaveCount)
	}
	snapAfter, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "snapshot after interleave", err)
	summary := verification.BuildVerificationSummary(verification.SummaryInput{
		Objectives:        []progress.Row{snapAfter.Rows[0]},
		Settlements:       afterSettlements,
		CurrentRevision:   liveRev,
		CurrentRootDigest: liveRoot,
		CurrentTurnID:     "turn-1",
	})
	if summary == nil || summary.RequestedCheck == nil || summary.RequestedCheck.Decision != "verified" {
		t.Fatalf("verification_summary disagrees with progress store: %+v", summary)
	}
	if summary.Attempts[0].CheckRef != "call-interleave" || summary.Attempts[0].ObjectiveDecision != "verified" {
		t.Fatalf("expected authoritative call-interleave as latest exact attempt: %+v", summary.Attempts[0])
	}

	// (b) Reverse ordering (authoritative THEN late provisional reconciler): no-op.
	lateProvisional := invocation.VerificationSettlement{
		ProgramID: "prog-interleave", TerminalOccurrenceID: "reconciled:prog-interleave",
		SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1",
		ObjectiveID: liveObj.ItemID, ToolCallID: "call-interleave",
		RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "unverifiable",
		DisplayName: checkerSrc, SettledAt: time.Now().UTC(),
	}
	inserted, err := bindings.RecordVerificationSettlement(t.Context(), lateProvisional)
	testutil.FailErr(t, "late provisional write after authoritative", err)
	if inserted {
		t.Fatal("late provisional reconciled row must be a no-op when authoritative row already exists")
	}
	reverseRows, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after reverse ordering", err)
	reverseCount := 0
	for _, s := range reverseRows {
		if s.ProgramID == "prog-interleave" {
			reverseCount++
			if s.TerminalOccurrenceID != TerminalOccurrenceKey("prog-interleave") || s.ObjectiveDecision != "verified" {
				t.Fatalf("authoritative winner corrupted by late provisional write: %+v", s)
			}
		}
	}
	if reverseCount != 1 {
		t.Fatalf("expected exactly 1 row after authoritative-then-provisional, got %d", reverseCount)
	}

	// (c) Competing reconcilers: second reconciler is a no-op.
	reconciler1 := invocation.VerificationSettlement{
		ProgramID: "prog-compete", TerminalOccurrenceID: "reconciled:prog-compete",
		SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1",
		ObjectiveID: liveObj.ItemID, ToolCallID: "call-compete",
		RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "unverifiable",
		DisplayName: checkerSrc, SettledAt: time.Now().UTC(),
	}
	reconciler2 := reconciler1
	reconciler2.TerminalOccurrenceID = "reconciled:prog-compete-second"
	ins1, err := bindings.RecordVerificationSettlement(t.Context(), reconciler1)
	testutil.FailErr(t, "first reconciler write", err)
	ins2, err := bindings.RecordVerificationSettlement(t.Context(), reconciler2)
	testutil.FailErr(t, "second competing reconciler write", err)
	if !ins1 || ins2 {
		t.Fatalf("competing reconcilers: want ins1=true, ins2=false, got ins1=%v ins2=%v", ins1, ins2)
	}
	competeRows, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after competing reconcilers", err)
	competeCount := 0
	for _, s := range competeRows {
		if s.ProgramID == "prog-compete" {
			competeCount++
		}
	}
	if competeCount != 1 {
		t.Fatalf("expected exactly 1 row after competing reconcilers, got %d", competeCount)
	}
}

type failOnceProgressStore struct {
	progress.Store
	failRemaining int
}

func (f *failOnceProgressStore) Apply(ctx context.Context, sessionID string, m progress.Mutation, opts progress.ApplyOptions) (progress.MutationResult, error) {
	if f.failRemaining > 0 {
		f.failRemaining--
		return progress.MutationResult{}, errors.New("injected progress store failure")
	}
	return f.Store.Apply(ctx, sessionID, m, opts)
}

func TestSettlementStorageFailureConvergesOnReplay(t *testing.T) {
	db := testdbfixture.Open(t, "settlement-converge.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	baseStore := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)
	bindings := recorder.VerificationBindings()

	mutation, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Run full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": "tox -e full", "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare mutation", err)
	added, err := baseStore.Apply(t.Context(), "sess-1", mutation, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply mutation", err)
	obj := added.Snapshot.Rows[0].Verification.Objective

	flaky := &failOnceProgressStore{Store: baseStore, failRemaining: 1}
	settler := Settler{Recorder: recorder, ProgressStore: flaky}
	binding := invocation.ProgramObjectiveBinding{
		SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call-flaky-1", ToolName: "command",
		RunDisposition: "exact", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.RootSessionID = "sess-1"
	tc.Identity.ToolCallID = "call-flaky-1"
	tc.Turn.UserIntentID = "turn-1"

	if err := settler.RecordPreSpawnRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"); err == nil {
		t.Fatal("expected injected progress store failure")
	}
	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after failure", err)
	if len(settlements) != 0 {
		t.Fatalf("settlement row written despite progress failure: %+v", settlements)
	}

	testutil.FailErr(t, "replay settlement", settler.RecordPreSpawnRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"))
	testutil.FailErr(t, "idempotent second replay", settler.RecordPreSpawnRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"))

	snap, err := baseStore.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress", err)
	if len(snap.Rows[0].Verification.History) != 1 {
		t.Fatalf("expected exactly 1 progress history attempt after replay, got %d", len(snap.Rows[0].Verification.History))
	}
	settlements, err = bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after replay", err)
	if len(settlements) != 1 {
		t.Fatalf("expected exactly 1 settlement row after replay, got %d", len(settlements))
	}
}

func seedRefusalProgramRows(t *testing.T, storeDB db.Handle, programID, receiptID, toolCallID, src string, includeInvokedZeroChild bool) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256(src)
	_, err := storeDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?), ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed refusal entries", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'verify', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed refusal messages", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES (?, ?, 'sess-1', 'asst-1', ?, 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'rejected', 0, ?)`,
		receiptID, testdbseed.DefaultProjectID, toolCallID, now)
	testutil.FailErr(t, "seed refusal receipt", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, stop_code, started_at, settled_at)
		VALUES (?, ?, ?, 1, 'cat', 'submitted', ?, 'output:src', 1, 'output:src', 1, 'rejected', 126, 'SURVEY_PATH_ESCAPE', ?, ?)`,
		programID, receiptID, "root-"+programID, srcHash, now, now)
	testutil.FailErr(t, "seed refusal program", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_sources (program_id, source_unit_id, source_id, revision, representation, sha256, start_byte, end_byte, detail_ref)
		VALUES (?, 'submitted', 'submitted', ?, 'utf8-no-bom', ?, 0, ?, 'output:src')`,
		programID, srcHash, srcHash, len(src))
	testutil.FailErr(t, "seed refusal source", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_nodes (program_id, node_id, source_unit_id, start_byte, end_byte, line, column_number, state)
		VALUES (?, 'node-1', 'submitted', 0, ?, 1, 1, 'reached')`,
		programID, len(src))
	testutil.FailErr(t, "seed refusal node", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_definitions (program_id, definition_digest, operation_id, owner, lifecycle, definition_json)
		VALUES (?, 'def-1', 'command', 'processes', 'durable_job', '{}')`, programID)
	testutil.FailErr(t, "seed refusal definition", err)
	// Program root row (excluded by e.id <> p.root_execution_id).
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_executions (id, program_id, node_id, ordinal, parent_execution_id, actor_id, scope_json, operation_id, definition_digest, arguments_representation, arguments_digest, arguments_ref, canonical, state, owner, lifecycle, owner_invoked, status_code, complete, publication_eligible, effect_certainty, started_at, settled_at)
		VALUES (?, ?, 'node-1', 1, '', 'actor-1', '{}', 'command', 'def-1', 'operation_arguments_v1', 'arg-0', 'ref-0', ?, 'refused', 'processes', 'durable_job', 1, 126, 0, 0, 'none', ?, ?)`,
		"root-"+programID, programID, src, now, now)
	testutil.FailErr(t, "seed root execution row", err)
	ordinal := 2
	if includeInvokedZeroChild {
		_, err = storeDB.ExecContext(t.Context(), `
			INSERT INTO invocation_program_executions (id, program_id, node_id, ordinal, parent_execution_id, actor_id, scope_json, operation_id, definition_digest, arguments_representation, arguments_digest, arguments_ref, canonical, state, owner, lifecycle, owner_invoked, status_code, complete, publication_eligible, effect_certainty, started_at, settled_at)
			VALUES (?, ?, 'node-1', ?, ?, 'actor-1', '{}', 'command', 'def-1', 'operation_arguments_v1', 'arg-ok', 'ref-ok', 'echo ok', 'completed', 'processes', 'durable_job', 1, 0, 1, 1, 'none', ?, ?)`,
			"child-ok-"+programID, programID, ordinal, "root-"+programID, now, now)
		testutil.FailErr(t, "seed owner-invoked zero-exit child", err)
		ordinal++
	}
	// Prepared/uninvoked child refused before owner invocation
	// (owner_invoked = 0, nonzero status, unknown effect_certainty).
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_executions (id, program_id, node_id, ordinal, parent_execution_id, actor_id, scope_json, operation_id, definition_digest, arguments_representation, arguments_digest, arguments_ref, canonical, state, owner, lifecycle, owner_invoked, status_code, complete, publication_eligible, effect_certainty, started_at, settled_at)
		VALUES (?, ?, 'node-1', ?, ?, 'actor-1', '{}', 'command', 'def-1', 'operation_arguments_v1', 'arg-ref', 'ref-ref', 'touch outside/denied.txt', 'refused', 'processes', 'durable_job', 0, 126, 0, 0, 'unknown', ?, ?)`,
		"child-refused-"+programID, programID, ordinal, "root-"+programID, now, now)
	testutil.FailErr(t, "seed prepared uninvoked refused child", err)
}

// refusedChecker is the stored source of a program refused before its owner ran; the
// settlement reads only the recorded refusal, never the path.
const refusedChecker = "touch outside/denied.txt"

func TestPreExecutionRefusalWithAdmittedActivityAndZeroChildrenIsUnstarted(t *testing.T) {
	storeDB := testdbfixture.Open(t, "pre-exec-refusal.db")
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(storeDB)
	bindings := recorder.VerificationBindings()
	pstore := progress.NewSQLStore(storeDB)

	mut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Check denied probe"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "repo/x", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": refusedChecker, "selector": "probe", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := pstore.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "seed progress", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	binding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-denied-1", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-denied-1", ToolName: "command", RunDisposition: "exact", Objective: obj,
	}
	seedRefusalProgramRows(t, storeDB, "prog-denied-1", "rec-denied-1", "call-denied-1", refusedChecker, false)
	testutil.FailErr(t, "record denied binding", bindings.RecordProgramObjective(t.Context(), binding))

	hasExec, err := bindings.HasProgramExecutions(t.Context(), "prog-denied-1")
	testutil.FailErr(t, "check HasProgramExecutions for prepared uninvoked refusal", err)
	if hasExec {
		t.Fatal("expected prepared/uninvoked refusal row and root row to NOT count as executed children")
	}
	unsettled, err := bindings.ListUnsettledTerminalObjectives(t.Context(), "sess-1")
	testutil.FailErr(t, "list unsettled for prepared refusal", err)
	if len(unsettled) != 1 || unsettled[0].ExecutedChildNo != 0 {
		t.Fatalf("expected reconciliation ExecutedChildNo=0 for prepared refusal, got %+v", unsettled)
	}

	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.RootSessionID = "sess-1"
	tc.Identity.ToolCallID = "call-denied-1"
	tc.Turn.UserIntentID = "turn-1"
	tc.Effects.Out = &tools.ToolInvocationOut{}

	settler := Settler{Recorder: recorder, ProgressStore: pstore}
	// Even when NonzeroCount and UncertainEffects reflect the refused
	// prepared row, durable owner_invoked=0 keeps it unstarted.
	err = settler.SettleProgram(t.Context(), &binding, refusedChecker, tc, TerminalOutcome{
		ProgramID: "prog-denied-1", State: "rejected", Status: 126,
		HasAdmittedActivity: true, CompletedEffects: 0, UncertainEffects: 1, NonzeroCount: 1, RefusalCode: "SURVEY_PATH_ESCAPE",
	})
	testutil.FailErr(t, "settle pre-execution confinement refusal", err)

	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 1 {
		t.Fatalf("expected 1 settlement, got %d", len(settlements))
	}
	got := settlements[0]
	if got.ExecutionState != "unstarted" || got.ObservedVerdict != "" || got.RefusalCode != "SURVEY_PATH_ESCAPE" {
		t.Fatalf("expected unstarted with omitted verdict and SURVEY_PATH_ESCAPE, got %+v", got)
	}

	// Real owner-invoked zero-exit child followed by refusal (0 effects, NonzeroCount=0) stays executed/unverifiable.
	postChildBinding := binding
	postChildBinding.ProgramID = "prog-post-child-refusal"
	postChildBinding.ToolCallID = "call-post-child-refusal"
	seedRefusalProgramRows(t, storeDB, "prog-post-child-refusal", "rec-post-child", "call-post-child-refusal", "echo ok && "+refusedChecker, true)
	testutil.FailErr(t, "record post-child binding", bindings.RecordProgramObjective(t.Context(), postChildBinding))

	hasExec, err = bindings.HasProgramExecutions(t.Context(), "prog-post-child-refusal")
	testutil.FailErr(t, "check HasProgramExecutions for owner-invoked zero-exit child", err)
	if !hasExec {
		t.Fatal("expected owner-invoked zero-exit child to count as executed")
	}
	unsettled, err = bindings.ListUnsettledTerminalObjectives(t.Context(), "sess-1")
	testutil.FailErr(t, "list unsettled for post-child refusal", err)
	if len(unsettled) != 1 || unsettled[0].ExecutedChildNo != 1 {
		t.Fatalf("expected reconciliation ExecutedChildNo=1 for post-child refusal, got %+v", unsettled)
	}

	tc.Identity.ToolCallID = "call-post-child-refusal"
	err = settler.SettleProgram(t.Context(), &postChildBinding, "echo ok && "+refusedChecker, tc, TerminalOutcome{
		ProgramID: "prog-post-child-refusal", State: "rejected", Status: 126,
		HasAdmittedActivity: true, CompletedEffects: 0, UncertainEffects: 0, NonzeroCount: 0, RefusalCode: "SURVEY_PATH_ESCAPE",
	})
	testutil.FailErr(t, "settle post-child refusal", err)
	settlements, err = bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after post-child refusal", err)
	var foundPostChild bool
	for _, s := range settlements {
		if s.ProgramID == "prog-post-child-refusal" {
			foundPostChild = true
			if s.ExecutionState != "executed" || s.ObservedVerdict != "unverifiable" || s.RefusalCode != "SURVEY_PATH_ESCAPE" {
				t.Fatalf("expected post-child refusal to remain executed/unverifiable, got %+v", s)
			}
		}
	}
	if !foundPostChild {
		t.Fatal("expected post-child refusal settlement row")
	}
}
