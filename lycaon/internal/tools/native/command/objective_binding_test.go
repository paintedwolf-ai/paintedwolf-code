package command

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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
	if id, ok, err := ValidateCommandObjectiveArgs(map[string]any{"command": "echo hi"}); err != nil || ok || id != "" {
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
			_, _, err := ValidateCommandObjectiveArgs(tc.args)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || !reject.BeforeEffect {
				t.Fatalf("expected BeforeEffect ToolReject, got %v", err)
			}
		})
	}
	id, ok, err := ValidateCommandObjectiveArgs(map[string]any{"command": "tox -e full", "objective_id": "p2", "verification": true})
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

	rootFn := func(_ context.Context, s string) string { return s }
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.ToolCallID = "call-1"
	tc.Turn.UserIntentID = "turn-1"
	resolved, err := ResolveObjective(t.Context(), store, rootFn, tc, "command", objID)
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

	// Wrong turn / intent rejects before launch.
	wrongTurn := tc
	wrongTurn.Turn.UserIntentID = "turn-2"
	if _, err := ResolveObjective(t.Context(), store, rootFn, wrongTurn, "command", objID); toolrejection.AsToolReject(err) == nil || !toolrejection.AsToolReject(err).BeforeEffect {
		t.Fatalf("wrong turn should reject BeforeEffect, got %v", err)
	}
	// Wrong session rejects before launch.
	wrongSess := func(context.Context, string) string { return "other-root" }
	if _, err := ResolveObjective(t.Context(), store, wrongSess, tc, "command", objID); toolrejection.AsToolReject(err) == nil || !toolrejection.AsToolReject(err).BeforeEffect {
		t.Fatalf("wrong session should reject BeforeEffect, got %v", err)
	}
	// Missing objective rejects before launch.
	if _, err := ResolveObjective(t.Context(), store, rootFn, tc, "command", "p99"); toolrejection.AsToolReject(err) == nil || !toolrejection.AsToolReject(err).BeforeEffect {
		t.Fatalf("missing objective should reject BeforeEffect, got %v", err)
	}
}

func TestPreSpawnRefusalPreservesEarlierFailureAndSettlementIsIdempotent(t *testing.T) {
	db := testdbfixture.Open(t, "settlement-idempotent.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)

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

	// Record an initial failed exact attempt.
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

	// Pre-spawn refusal on exact rerun MUST record blocked attempt in history & settlements
	// WITHOUT overwriting the earlier failed decision!
	rt := &ProgramRuntime{Recorder: recorder, ProgressStore: store}
	binding := invocation.ProgramObjectiveBinding{
		SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call-blocked-1", ToolName: "command",
		RunDisposition: "exact", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.ToolCallID = "call-blocked-1"
	tc.Turn.UserIntentID = "turn-1"
	rt.recordPreSpawnObjectiveRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED")
	// Repeat identical pre-spawn refusal -> idempotent!
	rt.recordPreSpawnObjectiveRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED")

	reloaded, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress", err)
	v := reloaded.Rows[0].Verification
	if v.Decision.Status != "failed" {
		t.Fatalf("pre-spawn refusal overwrote earlier failed decision: %+v", v.Decision)
	}
	if len(v.History) != 2 || v.History[1].Observation.RefusalCode != "CAPABILITY_REFUSED" || v.History[1].Decision.Reason != "blocked" {
		t.Fatalf("expected 2 history attempts (failed + blocked), got %+v", v.History)
	}
	settlements, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 1 || settlements[0].ExecutionState != "unstarted" || settlements[0].ObservedVerdict != "" || settlements[0].RefusalCode != "CAPABILITY_REFUSED" {
		t.Fatalf("expected 1 idempotent unstarted settlement, got %+v", settlements)
	}
}

func TestSettlementScreensSecretsBeforePersistence(t *testing.T) {
	db := testdbfixture.Open(t, "settlement-screening.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)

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

	rt := &ProgramRuntime{Recorder: recorder, ProgressStore: store}
	binding := invocation.ProgramObjectiveBinding{
		SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call-secret-refused", ToolName: "command",
		RunDisposition: "related", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.ToolCallID = "call-secret-refused"
	tc.Turn.UserIntentID = "turn-1"
	const rawSecret = "ghp_1234567890abcdef1234567890abcdef1234"
	const rawURLPass = "topsecretpass"
	cmd := "curl -H 'Authorization: Bearer " + rawSecret + "' https://user:" + rawURLPass + "@example.com/test"
	testutil.FailErr(t, "record refused command", rt.recordPreSpawnObjectiveRefusal(t.Context(), binding, cmd, tc, "CAPABILITY_REFUSED"))

	settlements, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 1 {
		t.Fatalf("expected 1 settlement, got %d", len(settlements))
	}
	if strings.Contains(settlements[0].DisplayName, rawSecret) || strings.Contains(settlements[0].DisplayName, rawURLPass) {
		t.Fatalf("unscreened secret persisted in display_name: %q", settlements[0].DisplayName)
	}
}

func TestSettlementCrossIntentAndMissingCurrentIdentityFailClosed(t *testing.T) {
	db := testdbfixture.Open(t, "settlement-cross-intent.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)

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

	rt := &ProgramRuntime{Recorder: recorder, ProgressStore: store}
	binding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-cross", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-cross", ToolName: "command",
		RunDisposition: "exact", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var crossTC tools.ToolContext
	crossTC.Identity.SessionID = "sess-1"
	crossTC.Identity.ToolCallID = "call-cross"
	crossTC.Turn.UserIntentID = "turn-other"
	crossTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-cross", ProgramID: "prog-cross", IsCheck: true,
			Command: "tox -e full", ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: "rev-1", SourceRootDigest: "root-digest", UserIntentID: "turn-other",
		},
	}
	run := &programRun{
		tool:             "command",
		source:           "tox -e full",
		objectiveBinding: &binding,
		tc:               crossTC,
	}
	testutil.FailErr(t, "settle cross-intent run", rt.settleProgramVerification(t.Context(), run, ProgramOutcome{ProgramID: "prog-cross", State: "completed", Status: 0}))
	snap, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after cross-intent", err)
	if snap.Rows[0].Verification.Decision.Status != "unverified" || len(snap.Rows[0].Verification.History) != 0 {
		t.Fatalf("cross-intent delivery mutated target objective: %+v", snap.Rows[0].Verification)
	}

	// Real matched-child settlement test:
	// (a) Missing current source identity (nil tc.Source.Observations) MUST fail closed
	//     even when captured sourceRun has matching rev/root-digest and child exited 0.
	// (b) Positive control with live matching sourceledger.Inventory certifies verified.
	workspace := t.TempDir()
	ledger := sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	liveRev, liveRoot := sourceledger.VerificationState(t.Context(), ledger.Inventory, workspace)
	if liveRev == "" || liveRoot == "" {
		t.Fatal("expected live source identity from workspace")
	}

	const checkerSrc = "tox -e full"
	mut2, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Run live full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": liveRoot, "version": liveRev},
			"predicate": map[string]any{"kind": "exit_status", "checker": checkerSrc, "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare live objective", err)
	added2, err := store.Apply(t.Context(), "sess-1", mut2, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply live objective", err)
	liveObj := added2.Snapshot.Rows[1].Verification.Objective
	liveDeclared := added2.Snapshot.Rows[1].Verification.DeclaredAt

	seedMatchedChild := func(programID, receiptID, toolCallID, childID string) {
		now := liveDeclared.Add(time.Second).UTC().Format(time.RFC3339Nano)
		srcHash := textfile.StringSHA256(checkerSrc)
		_, err := db.ExecContext(t.Context(), `
			INSERT OR IGNORE INTO session_entries (id, session_id, ord, created_at)
			VALUES ('entry-turn-1', 'sess-1', 1, ?), ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
		testutil.FailErr(t, "seed entries", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT OR IGNORE INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
			VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'verify', 1, 1, ?),
			       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
		testutil.FailErr(t, "seed messages", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
			VALUES (?, ?, 'sess-1', 'asst-1', ?, 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
			receiptID, testdbseed.DefaultProjectID, toolCallID, now)
		testutil.FailErr(t, "seed receipt", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, started_at, settled_at)
			VALUES (?, ?, ?, 1, 'cat', 'submitted', ?, 'output:src', 1, 'output:src', 1, 'completed', 0, ?, ?)`,
			programID, receiptID, "root-"+programID, srcHash, now, now)
		testutil.FailErr(t, "seed program", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO invocation_program_sources (program_id, source_unit_id, source_id, revision, representation, sha256, start_byte, end_byte, detail_ref)
			VALUES (?, 'submitted', 'submitted', ?, 'utf8-no-bom', ?, 0, ?, 'output:src')`,
			programID, srcHash, srcHash, len(checkerSrc))
		testutil.FailErr(t, "seed source", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO invocation_program_nodes (program_id, node_id, source_unit_id, start_byte, end_byte, line, column_number, state)
			VALUES (?, 'node-1', 'submitted', 0, ?, 1, 1, 'reached')`,
			programID, len(checkerSrc))
		testutil.FailErr(t, "seed node", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO invocation_program_definitions (program_id, definition_digest, operation_id, owner, lifecycle, definition_json)
			VALUES (?, 'def-1', 'command', 'processes', 'durable_job', '{}')`, programID)
		testutil.FailErr(t, "seed definition", err)
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO invocation_program_executions (id, program_id, node_id, ordinal, parent_execution_id, actor_id, scope_json, operation_id, definition_digest, arguments_representation, arguments_digest, arguments_ref, canonical, state, owner, lifecycle, owner_invoked, status_code, complete, publication_eligible, effect_certainty, started_at, settled_at)
			VALUES (?, ?, 'node-1', 1, ?, 'actor-1', '{}', 'command', 'def-1', 'operation_arguments_v1', 'arg-1', 'ref-1', ?, 'completed', 'processes', 'durable_job', 1, 0, 1, 1, 'completed', ?, ?)`,
			childID, programID, "root-"+programID, checkerSrc, now, now)
		testutil.FailErr(t, "seed matched child execution", err)
	}

	// (a) Fail closed when current source identity is unavailable (tc.Source.Observations == nil).
	seedMatchedChild("prog-failclosed", "rec-fc", "call-fc", "child-fc")
	fcBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-failclosed", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-fc", ToolName: "command",
		RunDisposition: "exact", Objective: liveObj, DeclaredAt: liveDeclared,
	}
	var fcTC tools.ToolContext
	fcTC.Identity.SessionID = "sess-1"
	fcTC.Identity.ToolCallID = "call-fc"
	fcTC.Turn.UserIntentID = "turn-1"
	fcTC.Source.WorkerBranchRoot = workspace
	fcTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-fc", ProgramID: "prog-failclosed", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "settle fail-closed run", rt.settleProgramVerification(t.Context(), &programRun{
		tool: "command", source: checkerSrc, objectiveBinding: &fcBinding, tc: fcTC,
	}, ProgramOutcome{ProgramID: "prog-failclosed", State: "completed", Status: 0}))
	snapFC, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after fail-closed", err)
	if snapFC.Rows[1].Verification.Decision.Status != "unverified" || snapFC.Rows[1].Verification.Decision.Reason != "unavailable_or_stale_subject" {
		t.Fatalf("missing current source identity did not fail closed through settleProgramVerification: %+v", snapFC.Rows[1].Verification.Decision)
	}

	// (b) Positive control: when live current source identity matches, settleProgramVerification certifies verified.
	seedMatchedChild("prog-pos", "rec-pos", "call-pos", "child-pos")
	posBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-pos", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-pos", ToolName: "command",
		RunDisposition: "exact", Objective: liveObj, DeclaredAt: liveDeclared,
	}
	posTC := fcTC
	posTC.Identity.ToolCallID = "call-pos"
	posTC.Source.Observations = ledger.Inventory
	posTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-pos", ProgramID: "prog-pos", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "settle positive control run", rt.settleProgramVerification(t.Context(), &programRun{
		tool: "command", source: checkerSrc, objectiveBinding: &posBinding, tc: posTC,
	}, ProgramOutcome{ProgramID: "prog-pos", State: "completed", Status: 0}))
	snapPos, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after positive control", err)
	if snapPos.Rows[1].Verification.Decision.Status != "verified" || snapPos.Rows[1].Verification.Decision.ReceiptID != "child-pos" {
		t.Fatalf("positive control failed to certify verified: %+v", snapPos.Rows[1].Verification.Decision)
	}
	settlements, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after positive control", err)
	var foundPos bool
	for _, s := range settlements {
		if s.ProgramID == "prog-pos" && s.ChildReceiptID == "child-pos" && s.AssertionSatisfied != nil && *s.AssertionSatisfied && s.ObjectiveDecision == "verified" {
			foundPos = true
		}
	}
	if !foundPos {
		t.Fatalf("positive control settlement missing expected child_receipt_id/assertion_satisfied: %+v", settlements)
	}

	// (c) Controlled interleaving test: terminal invocation_programs committed ->
	// ReconcileTerminalObjectives runs in the gap (producing provisional non-running row) ->
	// authoritative settleProgramVerification runs -> provisional row is REPLACED,
	// exactly 1 row exists for prog-interleave, and progress + verification_summary agree!
	seedMatchedChild("prog-interleave", "rec-interleave", "call-interleave", "child-interleave")
	interleaveBinding := invocation.ProgramObjectiveBinding{
		ProgramID: "prog-interleave", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-interleave", ToolName: "command",
		RunDisposition: "exact", DisplayName: checkerSrc,
		Objective: liveObj, DeclaredAt: liveDeclared, AdmittedAt: liveDeclared.Add(time.Second),
	}
	testutil.FailErr(t, "record interleave binding", recorder.RecordProgramObjective(t.Context(), interleaveBinding))

	// Gap: ReconcileTerminalObjectives runs BEFORE authoritative settleProgramVerification.
	testutil.FailErr(t, "reconcile in gap", verification.ReconcileTerminalObjectives(t.Context(), "sess-1", recorder, store))
	gapSettlements, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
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

	// Authoritative settleProgramVerification runs after the gap -> MUST replace provisional row!
	interleaveTC := posTC
	interleaveTC.Identity.ToolCallID = "call-interleave"
	interleaveTC.Effects.Out = &tools.ToolInvocationOut{
		SourceRun: &tools.SourceRunCapture{
			CheckID: "call-interleave", ProgramID: "prog-interleave", IsCheck: true,
			Command: checkerSrc, ExitCode: 0, Verdict: api.SourceVerdictPassed,
			SourceRevision: liveRev, SourceRootDigest: liveRoot, UserIntentID: "turn-1",
		},
	}
	testutil.FailErr(t, "authoritative settle after gap", rt.settleProgramVerification(t.Context(), &programRun{
		tool: "command", source: checkerSrc, objectiveBinding: &interleaveBinding, tc: interleaveTC,
	}, ProgramOutcome{ProgramID: "prog-interleave", State: "completed", Status: 0}))

	afterSettlements, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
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
		Objectives:        []progress.Row{snapAfter.Rows[1]},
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

	// (d) Reverse ordering (authoritative THEN late provisional reconciler):
	// late provisional write MUST be a no-op; authoritative row stays the sole winner.
	lateProvisional := invocation.VerificationSettlement{
		ProgramID: "prog-interleave", TerminalOccurrenceID: "reconciled:prog-interleave",
		SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1",
		ObjectiveID: liveObj.ItemID, ToolCallID: "call-interleave",
		RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "unverifiable",
		DisplayName: checkerSrc, SettledAt: time.Now().UTC(),
	}
	inserted, err := recorder.RecordVerificationSettlement(t.Context(), lateProvisional)
	testutil.FailErr(t, "late provisional write after authoritative", err)
	if inserted {
		t.Fatal("late provisional reconciled row must be a no-op when authoritative row already exists")
	}
	reverseRows, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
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

	// (e) Competing reconcilers for the same unsettled program: second reconciler is a no-op.
	reconciler1 := invocation.VerificationSettlement{
		ProgramID: "prog-compete", TerminalOccurrenceID: "reconciled:prog-compete",
		SessionID: "sess-1", RootSessionID: "sess-1", TurnID: "turn-1",
		ObjectiveID: liveObj.ItemID, ToolCallID: "call-compete",
		RunDisposition: "exact", ExecutionState: "executed", ObservedVerdict: "unverifiable",
		DisplayName: checkerSrc, SettledAt: time.Now().UTC(),
	}
	reconciler2 := reconciler1
	reconciler2.TerminalOccurrenceID = "reconciled:prog-compete-second"
	ins1, err := recorder.RecordVerificationSettlement(t.Context(), reconciler1)
	testutil.FailErr(t, "first reconciler write", err)
	ins2, err := recorder.RecordVerificationSettlement(t.Context(), reconciler2)
	testutil.FailErr(t, "second competing reconciler write", err)
	if !ins1 || ins2 {
		t.Fatalf("competing reconcilers: want ins1=true, ins2=false, got ins1=%v ins2=%v", ins1, ins2)
	}
	competeRows, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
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
	rt := &ProgramRuntime{Recorder: recorder, ProgressStore: flaky}
	binding := invocation.ProgramObjectiveBinding{
		SessionID: "sess-1", RootSessionID: "sess-1", ToolCallID: "call-flaky-1", ToolName: "command",
		RunDisposition: "exact", Objective: obj, DeclaredAt: time.Now().UTC(),
	}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-1"
	tc.Identity.ToolCallID = "call-flaky-1"
	tc.Turn.UserIntentID = "turn-1"

	// First attempt fails at ProgressStore.Apply -> returns error and writes NO settlement row.
	if err := rt.recordPreSpawnObjectiveRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"); err == nil {
		t.Fatal("expected injected progress store failure")
	}
	settlements, err := recorder.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after failure", err)
	if len(settlements) != 0 {
		t.Fatalf("settlement row written despite progress failure: %+v", settlements)
	}

	// Replay succeeds and converges both stores cleanly without duplicates.
	testutil.FailErr(t, "replay settlement", rt.recordPreSpawnObjectiveRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"))
	testutil.FailErr(t, "idempotent second replay", rt.recordPreSpawnObjectiveRefusal(t.Context(), binding, "tox -e full", tc, "CAPABILITY_REFUSED"))

	snap, err := baseStore.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress", err)
	if len(snap.Rows[0].Verification.History) != 1 {
		t.Fatalf("expected exactly 1 progress history attempt after replay, got %d", len(snap.Rows[0].Verification.History))
	}
	settlements, err = recorder.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after replay", err)
	if len(settlements) != 1 {
		t.Fatalf("expected exactly 1 settlement row after replay, got %d", len(settlements))
	}
}
