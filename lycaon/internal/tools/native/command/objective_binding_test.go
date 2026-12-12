package command

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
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
	tc := tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "sess-1", ToolCallID: "call-1"},
		Turn:     tools.TurnFacts{UserIntentID: "turn-1"},
	}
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
	tc := tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "sess-1", ToolCallID: "call-blocked-1"},
		Turn:     tools.TurnFacts{UserIntentID: "turn-1"},
	}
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
	tc := tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "sess-1", ToolCallID: "call-secret-refused"},
		Turn:     tools.TurnFacts{UserIntentID: "turn-1"},
	}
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
	run := &programRun{
		tool:             "command",
		source:           "tox -e full",
		objectiveBinding: &binding,
		tc: tools.ToolContext{
			Identity: tools.ToolIdentity{SessionID: "sess-1", ToolCallID: "call-cross"},
			Turn:     tools.TurnFacts{UserIntentID: "turn-other"},
			Effects: tools.ToolEffects{Out: &tools.ToolInvocationOut{
				SourceRun: &tools.SourceRunCapture{
					CheckID: "call-cross", ProgramID: "prog-cross", IsCheck: true,
					Command: "tox -e full", ExitCode: 0, Verdict: api.SourceVerdictPassed,
					SourceRevision: "rev-1", SourceRootDigest: "root-digest", UserIntentID: "turn-other",
				},
			}},
		},
	}
	testutil.FailErr(t, "settle cross-intent run", rt.settleProgramVerification(t.Context(), run, ProgramOutcome{ProgramID: "prog-cross", State: "completed", Status: 0}))
	snap, err := store.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "reload progress after cross-intent", err)
	if snap.Rows[0].Verification.Decision.Status != "unverified" || len(snap.Rows[0].Verification.History) != 0 {
		t.Fatalf("cross-intent delivery mutated target objective: %+v", snap.Rows[0].Verification)
	}

	// Missing current source identity (nil tc.Source.Observations) must fail closed
	// even when captured sourceRun had matching rev-1 / root-digest.
	actual := progress.VerificationArtifact{Kind: "source_tree", Identity: "", Version: ""}
	obs := progress.VerificationObservation{
		ReceiptID: "child-1", Objective: obj, Method: "child_exit",
		Selector: "full", Observed: "0", Executed: true,
	}
	dec := obj.Evaluate(actual, obs)
	if dec.Status != "unverified" || dec.Reason != "unavailable_or_stale_subject" {
		t.Fatalf("missing current source identity did not fail closed: %+v", dec)
	}
}

type failOnceProgressStore struct {
	progress.Store
	failRemaining int
}

func (f *failOnceProgressStore) Apply(ctx context.Context, sessionID string, m progress.Mutation, opts progress.ApplyOptions) (progress.ApplyResult, error) {
	if f.failRemaining > 0 {
		f.failRemaining--
		return progress.ApplyResult{}, errors.New("injected progress store failure")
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
	tc := tools.ToolContext{
		Identity: tools.ToolIdentity{SessionID: "sess-1", ToolCallID: "call-flaky-1"},
		Turn:     tools.TurnFacts{UserIntentID: "turn-1"},
	}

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
