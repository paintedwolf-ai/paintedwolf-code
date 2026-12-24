package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

var settlementStopCases = []struct {
	name           string
	in             *portablepython.DatabaseSettlement
	report         *pythonruntime.SettlementReport
	wantNil        bool
	wantCode       policycode.Code
	wantFlag       string
	wantNotFlag    string
	wantDBCommits  int64
	wantPubFiles   int64
	wantOverlayPen bool
}{
	{name: "nil", in: nil, wantNil: true},
	{name: "published", in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabasePublished}, wantNil: true},
	{name: "overlay_pending", in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseOverlayPending}, wantNil: true},
	{
		name: "failure_after_commit",
		in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabasePublished, Reason: string(shell.Execution),
			RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Reason: string(shell.Execution), Generation: 2}}},
		wantCode:      policycode.CommandDatabaseStopped,
		wantFlag:      "database_execution",
		wantNotFlag:   "database_partial_settlement",
		wantDBCommits: 1,
	},
	{
		name:     "conflict",
		in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "stale_generation", Objects: []string{"notes"}},
		wantCode: policycode.CommandDatabaseStopped,
		wantFlag: "database_conflict",
	},
	{
		name: "partial_settlement_db_committed_late_file_conflict",
		in: (portablepython.SettlementDecision{
			ExecutionID:      "exec-1",
			Kind:             portablepython.CommitKindMixed,
			Decision:         portablepython.DatabasePartialSettlement,
			RestoreAvailable: true,
			CommittedSteps:   []string{"root:main"},
			RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
		}).ToDatabaseSettlement(),
		wantCode:      policycode.CommandDatabaseStopped,
		wantFlag:      "database_partial_settlement",
		wantDBCommits: 1,
	},
	{
		name: "failure_after_commit_with_pending_files",
		in: (portablepython.SettlementDecision{
			ExecutionID:  "exec-pending",
			Kind:         portablepython.CommitKindMixed,
			Decision:     portablepython.DatabaseOverlayPending,
			Reason:       string(shell.Execution),
			RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Reason: string(shell.Execution), Generation: 2}},
		}).ToDatabaseSettlement(),
		wantCode:       policycode.CommandDatabaseStopped,
		wantFlag:       "database_execution",
		wantDBCommits:  1,
		wantOverlayPen: true,
	},
	{
		name: "partial_settlement_file_steps_do_not_imply_db_commit",
		in: (portablepython.SettlementDecision{
			ExecutionID:    "exec-2",
			Kind:           portablepython.CommitKindFileOnly,
			Decision:       portablepython.DatabasePartialSettlement,
			CommittedSteps: []string{"file:a.txt"},
		}).ToDatabaseSettlement(),
		report: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
		},
		wantCode:      policycode.CommandDatabaseStopped,
		wantFlag:      "database_partial_settlement",
		wantDBCommits: 0,
		wantPubFiles:  1,
	},
	{
		name:     "discarded",
		in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseDiscarded, DiscardedStatements: 3},
		wantCode: policycode.CommandDatabaseStopped,
		wantFlag: "database_discarded",
	},
	{
		name: "approval_pending",
		in: &portablepython.DatabaseSettlement{
			Outcome:      portablepython.DatabaseRefused,
			RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabaseRefused, Reason: string(shell.ReviewDenied), Review: &shell.StagedReviewRecord{Decision: shell.ReviewDecisionPending}}},
		},
		wantCode: policycode.CommandDatabaseStopped,
		wantFlag: "database_review",
	},
	{
		name: "approval_denied",
		in: &portablepython.DatabaseSettlement{
			Outcome:      portablepython.DatabaseRefused,
			RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabaseRefused, Reason: string(shell.ReviewDenied), Review: &shell.StagedReviewRecord{Decision: shell.ReviewDecisionDenied}}},
		},
		wantCode:    policycode.CommandDatabaseStopped,
		wantFlag:    "database_denied",
		wantNotFlag: "database_review",
	},
	{
		name: "unsupported_shape_from_root",
		in: &portablepython.DatabaseSettlement{
			Outcome: portablepython.DatabaseRefused,
			RootOutcomes: []portablepython.DatabaseRootOutcome{
				{Root: "root.db", Outcome: portablepython.DatabaseRefused, Code: policycode.CommandDatabaseShapeUnsupported, Reason: string(shell.ShapeNullableKey), Objects: []string{"notes"}},
			},
		},
		wantCode: policycode.CommandDatabaseShapeUnsupported,
	},
	{
		name: "unsupported_shape_after_published_root_preserves_confirmed_effects",
		in: (portablepython.SettlementDecision{
			ExecutionID:      "exec-shape-after-commit",
			Kind:             portablepython.CommitKindRootOnly,
			Decision:         portablepython.DatabasePartialSettlement,
			RestoreAvailable: true,
			CommittedSteps:   []string{"db_commit:a.db"},
			RootOutcomes: []portablepython.DatabaseRootOutcome{
				{Root: "a.db", Outcome: portablepython.DatabasePublished, Generation: 2},
				{Root: "b.db", Outcome: portablepython.DatabaseRefused, Code: policycode.CommandDatabaseShapeUnsupported, Reason: string(shell.ShapeNullableKey), Objects: []string{"notes"}},
			},
		}).ToDatabaseSettlement(),
		wantCode:      policycode.CommandDatabaseStopped,
		wantFlag:      "database_partial_settlement",
		wantDBCommits: 1,
	},
	{
		name: "unsupported_shape_with_interrupted_preserves_uncertainty",
		in: (portablepython.SettlementDecision{
			ExecutionID:    "exec-shape-interrupted",
			Kind:           portablepython.CommitKindRootOnly,
			Decision:       portablepython.DatabaseInterrupted,
			CommittedSteps: []string{"db_commit:a.db"},
			RootOutcomes: []portablepython.DatabaseRootOutcome{
				{Root: "a.db", Outcome: portablepython.DatabasePublished, Generation: 2},
				{Root: "b.db", Outcome: portablepython.DatabaseRefused, Code: policycode.CommandDatabaseShapeUnsupported, Reason: string(shell.ShapeNullableKey)},
			},
		}).ToDatabaseSettlement(),
		wantCode:      policycode.CommandDatabaseStateUnverified,
		wantFlag:      "database_uncertain",
		wantDBCommits: 1,
	},
	{
		name: "interrupted_preserves_confirmed_db_root",
		in: (portablepython.SettlementDecision{
			ExecutionID:    "exec-3",
			Kind:           portablepython.CommitKindRootOnly,
			Decision:       portablepython.DatabaseInterrupted,
			CommittedSteps: []string{"root:main"},
			RootOutcomes:   []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 3}},
		}).ToDatabaseSettlement(),
		wantCode:      policycode.CommandDatabaseStateUnverified,
		wantFlag:      "database_uncertain",
		wantDBCommits: 1,
	},
}

func TestPythonDatabaseSettlementStopClassifications(t *testing.T) {
	t.Parallel()
	for _, tc := range settlementStopCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PythonDatabaseSettlementStop(tc.in, tc.report)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Code != tc.wantCode || !got.NoFallback {
				t.Fatalf("got %+v, want code %s NoFallback=true", got, tc.wantCode)
			}
			if tc.wantFlag != "" && got.Data[tc.wantFlag] != true {
				t.Fatalf("flag %s not set in %+v", tc.wantFlag, got.Data)
			}
			if tc.wantNotFlag != "" && got.Data[tc.wantNotFlag] == true {
				t.Fatalf("flag %s must not be set in %+v", tc.wantNotFlag, got.Data)
			}
			if got.Data["database_commits"] != tc.wantDBCommits {
				t.Fatalf("database_commits = %v, want %d", got.Data["database_commits"], tc.wantDBCommits)
			}
			if got.Data["database_published_files"] != tc.wantPubFiles {
				t.Fatalf("database_published_files = %v, want %d", got.Data["database_published_files"], tc.wantPubFiles)
			}
			if (got.Data["database_overlay_pending"] == true) != tc.wantOverlayPen {
				t.Fatalf("database_overlay_pending = %v, want %t", got.Data["database_overlay_pending"], tc.wantOverlayPen)
			}
		})
	}
}

func TestPythonTerminalRejectionPreservesConfirmedDatabaseEffects(t *testing.T) {
	t.Parallel()
	resp := &portablepython.ToolResponse{
		Stop: &pythonruntime.TerminalStop{
			Code:   policycode.CommandRevisionConflict,
			Reason: "file changed concurrently",
		},
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
			Conflicts: []pythonruntime.RevisionConflict{{Target: pythonruntime.CanonicalTarget{RelPath: "b.txt"}, ExpectedRevision: "r1", ActualRevision: "r2"}},
		},
		Databases: &portablepython.DatabaseSettlement{
			Outcome:          portablepython.DatabasePartialSettlement,
			RestoreAvailable: true,
			OverlayPending:   true,
			RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
		},
	}
	got := pythonTerminalRejectionForTurn(resp, tools.ToolContext{})
	if got == nil || got.Code != policycode.CommandRevisionConflict {
		t.Fatalf("got %+v, want %s", got, policycode.CommandRevisionConflict)
	}
	if got.Data["database_commits"] != int64(1) || got.Data["database_published_files"] != int64(1) || got.Data["prior_completed_effects"] != 2 || got.Data["database_restore_available"] != true || got.Data["database_overlay_pending"] != true {
		t.Fatalf("confirmed database/file effects not preserved: %+v", got.Data)
	}
}

func TestDatabaseStopHandlesConflictAndUnsupportedShape(t *testing.T) {
	t.Parallel()
	shape := DatabaseStop(shell.Unsupported, &shell.UnsupportedShapeError{
		Reason: shell.ShapeNullableKey,
		Object: "events",
	}, shell.Result{})
	if shape.Code != policycode.CommandDatabaseShapeUnsupported || shape.Data["database_shape_nullable_key"] != true || !slices.Equal(shape.Data["database_objects"].([]string), []string{"events"}) {
		t.Fatalf("unexpected shape stop: %+v", shape)
	}
	conflict := DatabaseStop(shell.Stale, &shell.ConflictError{
		Reason:  "changeset_conflict",
		Objects: []string{"notes"},
	}, shell.Result{})
	if conflict.Code != policycode.CommandDatabaseStopped || conflict.Data["database_conflict"] != true || conflict.Data["database_kind"] != "changeset_conflict" || !slices.Equal(conflict.Data["database_objects"].([]string), []string{"notes"}) {
		t.Fatalf("unexpected conflict stop: %+v", conflict)
	}
}

// Each reason for an edit request that changed nothing leads to one next step.
func TestEditRequestStopNamesOneCause(t *testing.T) {
	t.Parallel()
	causes := []string{"edit_request_stale", "edit_request_unmatched", "edit_request_unproven", "edit_request_closed"}
	for _, tc := range []struct {
		reason string
		moved  []string
		want   string
	}{
		{reason: "source_changed", want: "edit_request_stale"},
		{reason: "unsafe_rename", moved: []string{"a.go"}, want: "edit_request_stale"},
		{reason: "no_target_matched", want: "edit_request_unmatched"},
		{reason: "unsafe_rename", want: "edit_request_unproven"},
		{reason: "plan_already_applied", want: "edit_request_closed"},
		{reason: "write_failed"},
	} {
		err := &shell.IntentOutcomeError{PlanID: "plan", State: "refused", Reason: tc.reason, MovedSources: tc.moved}
		stop := DatabaseStop(shell.EditRefused, errors.Join(err), shell.Result{Commits: []shell.Commit{{}}})
		if stop.Code != policycode.CommandEditRequestRefused || stop.Data["edit_request_plan"] != "plan" || stop.Data["database_commits"] != int64(1) {
			t.Fatalf("%s: %+v", tc.reason, stop)
		}
		for _, cause := range causes {
			if set := stop.Data[cause] == true; set != (cause == tc.want) {
				t.Fatalf("%s with moved files %v: %s = %t, want only %q", tc.reason, tc.moved, cause, set, tc.want)
			}
		}
		if moved, _ := stop.Data["edit_request_moved_files"].([]string); !slices.Equal(moved, tc.moved) {
			t.Fatalf("%s: moved files %v", tc.reason, moved)
		}
	}
}

type settlementNoSource struct{}

func (settlementNoSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "epoch", Tables: map[string][][]any{"snapshot": {{int64(1), "epoch", "visible"}}}}, nil
}
func (settlementNoSource) Close() error { return nil }

type settlementFixtureBudget struct{ held atomic.Int64 }

func (b *settlementFixtureBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n < 0 {
		return nil, errors.New("negative reservation")
	}
	b.held.Add(n)
	return func() { b.held.Add(-n) }, nil
}

type scopedStepEvent struct {
	ruleID   string
	resolved oar.ResolvedSteps
}

type settlementObservation struct {
	recorder *oar.RuleBranchRecorder
	steps    []scopedStepEvent
}

type settlementObsKey struct{}

type settlementStopEnv struct {
	svc      *portablepython.Service
	block    *toolfeedback.BlockPlane
	reach    toolreach.Request
	frame    *workspace.Frame
	broker   shell.Broker
	budget   *settlementFixtureBudget
	order    []string
	roots    map[string]string
	writable map[string]bool
	keys     []string
	receipts *portablepython.SettlementStore
	memStore *pythondocuments.MemoryDocumentStore
}

func newSettlementStopEnv(t *testing.T) *settlementStopEnv {
	t.Helper()
	ctx := t.Context()
	imageDir, err := portablepython.DiscoverImageDir()
	if err != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatalf("required portable Python image unavailable: %v", err)
		}
		t.Skip("staged portable Python image unavailable")
	}
	svc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: imageDir, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(context.Background())) })

	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load oar schema", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	bp := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}
	reach := promptstest.StockToolReach(t, "command").WithProgramTable(toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}}))

	private, virtual := t.TempDir(), t.TempDir()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s", Actor: "coordinator"},
		Roots: []workspace.Root{
			{ID: "root-a", Label: "alpha", Variable: "alpha", Authority: "v1", Visible: true},
			{ID: "root-b", Label: "beta", Variable: "beta", Authority: "v1", Visible: true},
		},
	}}
	dir := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close workspace dir", dir.Close()) })
	frame, err := dir.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture frame", err)
	broker, err := frame.StoredBroker(virtual, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return settlementNoSource{}, settlementNoSource{}, nil
	})
	testutil.FailErr(t, "stored broker", err)
	budget := new(settlementFixtureBudget)

	entries := frame.Entries()
	order := make([]string, 0, len(entries))
	rootsMap := make(map[string]string, len(entries))
	writableMap := make(map[string]bool, len(entries))
	keys := make([]string, 0, len(entries))
	for i, e := range entries {
		operand := filepath.Join(virtual, e.Name)
		res, runErr := shell.Run(ctx, shell.Invocation{
			Args:        []string{operand, "CREATE TABLE t(id INTEGER PRIMARY KEY, val TEXT); INSERT INTO t VALUES(1,'seed')"},
			Broker:      broker,
			Budget:      budget,
			Stdout:      io.Discard,
			OperationID: fmt.Sprintf("seed-%d", i),
			AdmitWrite:  func(context.Context, shell.Write) error { return nil },
		})
		if runErr != nil || res.Status != 0 {
			t.Fatalf("seed %s failed: res=%+v err=%v", e.Name, res, runErr)
		}
		order = append(order, e.Name)
		rootsMap[e.Name] = operand
		writableMap[e.Name] = true
		keys = append(keys, e.Key)
	}
	receipts := settlementtest.Open(t, t.TempDir())
	memStore := pythondocuments.NewMemoryDocumentStore()
	return &settlementStopEnv{
		svc: svc, block: bp, reach: reach, frame: frame, broker: broker, budget: budget,
		order: order, roots: rootsMap, writable: writableMap, keys: keys, receipts: receipts, memStore: memStore,
	}
}

func refusalDetails(t *testing.T, refusal *guidance.Refusal) map[string]any {
	t.Helper()
	if len(refusal.Facts.Feedback) != 1 || refusal.Facts.Feedback[0].Code != refusal.Code().String() {
		t.Fatalf("unexpected refusal feedback envelope: code=%q feedback=%+v", refusal.Code(), refusal.Facts.Feedback)
	}
	return refusal.Facts.Feedback[0].Details
}

func (e *settlementStopEnv) evaluateDelivery(t *testing.T, code string, stop *toolrejection.ToolReject) (*guidance.Refusal, *settlementObservation) {
	t.Helper()
	obs := &settlementObservation{recorder: &oar.RuleBranchRecorder{}}
	ctx := context.WithValue(toolreach.WithRequest(t.Context(), e.reach), settlementObsKey{}, obs)
	err := e.block.RejectObservation(ctx, "python", toolcontract.CoordinatorProfileID, map[string]any{"code": code}, stop)
	var refusal *guidance.Refusal
	if !errors.As(err, &refusal) || refusal == nil {
		t.Fatalf("RejectObservation did not return typed *guidance.Refusal: %v", err)
	}
	if refusal.Facts.Outcome != api.ToolResultOutcomeRejected || !errors.Is(refusal, stop) {
		t.Fatalf("refusal outcome/cause mismatch: facts=%+v err=%v", refusal.Facts, err)
	}
	if d := refusalDetails(t, refusal); d[oar.PolicyAnchorDetailKey] != oar.AnchorToolRejected {
		t.Fatalf("policy anchor = %v, want %s", d[oar.PolicyAnchorDetailKey], oar.AnchorToolRejected)
	}
	return refusal, obs
}

func (e *settlementStopEnv) countRows(t *testing.T, rootName string) string {
	t.Helper()
	var out strings.Builder
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"-readonly", e.roots[rootName], "SELECT count(*) FROM t"},
		Broker: e.broker,
		Budget: e.budget,
		Stdout: &out,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("query %s failed: res=%+v err=%v", rootName, res, err)
	}
	return strings.TrimSpace(out.String())
}

func (e *settlementStopEnv) assertReplayRejectedAndRestoreWorks(t *testing.T, rootName string, ro portablepython.DatabaseRootOutcome) {
	t.Helper()
	if ro.Outcome != portablepython.DatabasePublished || !ro.RestoreAvailable || ro.RestoreGeneration <= 0 || ro.OperationID == "" {
		t.Fatalf("committed root missing restore/operation authority: %+v", ro)
	}
	if got := e.countRows(t, rootName); got != "0" {
		t.Fatalf("committed root %s row count = %s, want 0", rootName, got)
	}
	// Replaying the committed OperationID must be rejected as already published without double-committing.
	_, replayErr := shell.Run(t.Context(), shell.Invocation{
		Args:        []string{e.roots[rootName], "INSERT INTO t VALUES(3, 'replay')"},
		Broker:      e.broker,
		Budget:      e.budget,
		Stdout:      io.Discard,
		OperationID: ro.OperationID,
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
	})
	if shell.Kind(replayErr) != shell.AlreadyPublished {
		t.Fatalf("replay of committed operation %s: err=%v (kind=%s), want %s", ro.OperationID, replayErr, shell.Kind(replayErr), shell.AlreadyPublished)
	}
	if got := e.countRows(t, rootName); got != "0" {
		t.Fatalf("replay altered committed root %s: rows=%s, want 0", rootName, got)
	}
	// Host-only restore must roll back the committed database to pre-invocation state.
	_, restoreErr := shell.Restore(t.Context(), shell.Invocation{
		Args:        []string{e.roots[rootName]},
		Broker:      e.broker,
		Budget:      e.budget,
		Stdout:      io.Discard,
		OperationID: "restore-" + ro.OperationID,
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
	}, ro.RestoreGeneration)
	testutil.FailErr(t, "host-only restore", restoreErr)
	if got := e.countRows(t, rootName); got != "1" {
		t.Fatalf("restored root %s row count = %s, want 1", rootName, got)
	}
}

func assertRuleBranchTaken(t *testing.T, obs *settlementObservation, ruleID, branchID string, wantTrue, wantFalse int) {
	t.Helper()
	key := ruleID + "#" + branchID
	hit := obs.recorder.Hits[key]
	if hit == nil || hit.TakenTrue != wantTrue || hit.TakenFalse != wantFalse {
		t.Fatalf("branch %s hit = %+v, want TakenTrue=%d TakenFalse=%d", key, hit, wantTrue, wantFalse)
	}
}

func assertSuppressedDatabaseDelivery(t *testing.T, want policycode.Code, refusal *guidance.Refusal, obs *settlementObservation) {
	t.Helper()
	d, code := refusalDetails(t, refusal), want.String()
	if !slices.Equal(refusal.Facts.Codes, []policycode.Code{want}) || d[oar.PolicyRuleDetailKey] != code {
		t.Fatalf("unexpected matched rule/code: codes=%v rule=%v", refusal.Facts.Codes, d[oar.PolicyRuleDetailKey])
	}
	assertRuleBranchTaken(t, obs, code, "when", 1, 0)
	if want == policycode.CommandDatabaseStopped {
		assertRuleBranchTaken(t, obs, code, "steps[0].when", 0, 1)
		assertRuleBranchTaken(t, obs, code, "steps[1].when", 0, 1)
	}
	for _, step := range obs.steps {
		if step.ruleID != code || step.resolved.Err != nil || len(step.resolved.Calls) != 0 {
			t.Fatalf("a settled stop offered a next call: %+v", step)
		}
	}
	if nextCalls, hasNext := d[api.ToolFeedbackNextCalls]; hasNext {
		t.Fatalf("suppressed settlement stop must not emit next_calls: %+v", nextCalls)
	}
}

// TestPythonDatabaseSettlementStopFromProductionSettlement proves through real
// settlement_publish.go execution and invocation-scoped OAR evaluation what
// outcomes reach PythonDatabaseSettlementStop, verifies typed delivery evidence,
// distinguishes permissible recovery from suppression, and proves restore
// authority and replay rejection on committed work.
func TestPythonDatabaseSettlementStopFromProductionSettlement(t *testing.T) {
	prev := oar.ActiveRuleBranchRecorder.Swap(&oar.RuleBranchRecorder{
		SelectRecorder: func(ctx context.Context) *oar.RuleBranchRecorder {
			if obs, _ := ctx.Value(settlementObsKey{}).(*settlementObservation); obs != nil {
				return obs.recorder
			}
			return nil
		},
		SelectNextSteps: func(ctx context.Context) oar.NextStepObserver {
			if obs, _ := ctx.Value(settlementObsKey{}).(*settlementObservation); obs != nil {
				return func(r *oar.Rule, steps oar.ResolvedSteps) {
					obs.steps = append(obs.steps, scopedStepEvent{ruleID: r.ID, resolved: steps})
				}
			}
			return nil
		},
	})
	t.Cleanup(func() { oar.ActiveRuleBranchRecorder.Store(prev) })

	t.Run("positive_control_permissible_discovery_next_step", verifyDiscoveryNextStep)
	t.Run("preflight_excludes_shape_unsupported_after_first_root", verifyShapeRefusedBeforeFirstSave)
	t.Run("later_root_commit_failure_after_first_commit", verifyLaterRootConflict)
	t.Run("file_conflict_after_database_commit", verifyFileConflictAfterSave)
	t.Run("interruption_after_database_commit", verifyInterruptionAfterSave)
}

func verifyDiscoveryNextStep(t *testing.T) {
	env := newSettlementStopEnv(t)
	first := env.order[0]
	stop := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseStopped,
		Data: map[string]any{
			"tool":                      "python",
			"database_kind":             string(shell.UnknownObject),
			"database_invalid":          true,
			"database_commits":          int64(0),
			"database_published_files":  int64(0),
			"program_effects_final":     true,
			"program_completed_effects": int64(0),
			"program_uncertain_effects": int64(0),
		},
		DatabaseDiscovery: func(context.Context, string, string) (string, string) {
			return workspace.QuotedOperand("db", first), ""
		},
		NoFallback: true,
	}
	refusal, obs := env.evaluateDelivery(t, "db.execute('SELECT * FROM missing')", stop)
	d := refusalDetails(t, refusal)
	if !slices.Equal(refusal.Facts.Codes, []policycode.Code{policycode.CommandDatabaseStopped}) || d[oar.PolicyRuleDetailKey] != policycode.CommandDatabaseStopped.String() {
		t.Fatalf("unexpected positive control rule/code: codes=%v rule=%v", refusal.Facts.Codes, d[oar.PolicyRuleDetailKey])
	}
	assertRuleBranchTaken(t, obs, policycode.CommandDatabaseStopped.String(), "when", 1, 0)
	assertRuleBranchTaken(t, obs, policycode.CommandDatabaseStopped.String(), "steps[0].when", 1, 0)
	assertRuleBranchTaken(t, obs, policycode.CommandDatabaseStopped.String(), "steps[0].reach", 1, 0)
	assertRuleBranchTaken(t, obs, policycode.CommandDatabaseStopped.String(), "steps[1].when", 0, 1)
	if len(obs.steps) != 1 || obs.steps[0].ruleID != policycode.CommandDatabaseStopped.String() || obs.steps[0].resolved.Err != nil || len(obs.steps[0].resolved.Calls) != 1 {
		t.Fatalf("positive control expected 1 permissible recovery call, got %+v", obs.steps)
	}
	call := obs.steps[0].resolved.Calls[0]
	if call.Tool != "command" || call.Program != "sqlite3" || call.Partial {
		t.Fatalf("positive control emitted unexpected recovery call: %+v", call)
	}
	if _, hasNext := d[api.ToolFeedbackNextCalls]; !hasNext {
		t.Fatalf("positive control refusal missing typed %s detail: %+v", api.ToolFeedbackNextCalls, d)
	}
}

func verifyShapeRefusedBeforeFirstSave(t *testing.T) {
	env := newSettlementStopEnv(t)
	first, second := env.order[0], env.order[1]
	code := fmt.Sprintf(`
import os, sqlite3
db1 = sqlite3.connect(os.environ['db'] + '/%s')
db1.execute("INSERT INTO t VALUES(2, 'from-first')")
db1.commit()
db1.close()
db2 = sqlite3.connect(os.environ['db'] + '/%s')
db2.execute("CREATE TABLE bad(k TEXT PRIMARY KEY)")
db2.execute("INSERT INTO bad VALUES(NULL)")
db2.commit()
db2.close()
`, first, second)
	resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "prod-preflight-shape",
		RawArgs:     map[string]any{"code": code},
		CallID:      "prod-preflight-shape",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       env.memStore,
		RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement:  portablepython.SettlementOptions{Store: env.receipts},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
			return portablepython.Databases{
				Namespace: env.frame.Namespace(),
				Order:     env.order,
				Roots:     env.roots,
				Writable:  env.writable,
				Broker:    env.broker,
				Budget:    env.budget,
				Validate: func(ctx context.Context, _ ...string) error {
					return env.frame.Guard(ctx, env.keys, func() error { return nil })
				},
				SettlementStore: env.receipts,
				AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
			}, nil
		}},
	})
	testutil.FailErr(t, "execute", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused || resp.Databases.RestoreAvailable {
		t.Fatalf("expected clean preflight DatabaseRefused without restore, got %+v", resp.Databases)
	}
	if got := env.countRows(t, first); got != "1" {
		t.Fatalf("first root committed despite second root unsupported shape: rows=%s", got)
	}
	stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
	if stop == nil || stop.Code != policycode.CommandDatabaseShapeUnsupported {
		t.Fatalf("got %+v, want %s", stop, policycode.CommandDatabaseShapeUnsupported)
	}
	refusal, obs := env.evaluateDelivery(t, code, stop)
	d := refusalDetails(t, refusal)
	if !slices.Equal(refusal.Facts.Codes, []policycode.Code{policycode.CommandDatabaseShapeUnsupported}) || d[oar.PolicyRuleDetailKey] != policycode.CommandDatabaseShapeUnsupported.String() {
		t.Fatalf("unexpected shape rule/code: codes=%v rule=%v", refusal.Facts.Codes, d[oar.PolicyRuleDetailKey])
	}
	assertRuleBranchTaken(t, obs, policycode.CommandDatabaseShapeUnsupported.String(), "when", 1, 0)
	if d["database_commits"] != int64(0) || d["database_published_files"] != int64(0) || d["program_completed_effects"] != int64(0) || d["program_uncertain_effects"] != int64(0) || d["program_effects_final"] != true || d["database_shape_nullable_key"] != true {
		t.Fatalf("unexpected delivered shape facts: %+v", d)
	}
	if _, hasNext := d[api.ToolFeedbackNextCalls]; hasNext {
		t.Fatalf("shape refusal must not emit next_calls: %+v", d[api.ToolFeedbackNextCalls])
	}
}

func verifyLaterRootConflict(t *testing.T) {
	env := newSettlementStopEnv(t)
	first, second := env.order[0], env.order[1]
	code := fmt.Sprintf(`
import os, sqlite3
for name in (%q, %q):
    db = sqlite3.connect(os.environ['db'] + '/' + name)
    db.execute("DELETE FROM t WHERE id=1")
    db.commit()
    db.close()
`, first, second)
	resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "prod-later-root-fail",
		RawArgs:     map[string]any{"code": code},
		CallID:      "prod-later-root-fail",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       env.memStore,
		RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement:  portablepython.SettlementOptions{Store: env.receipts},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
			return portablepython.Databases{
				Namespace: env.frame.Namespace(),
				Order:     env.order,
				Roots:     env.roots,
				Writable:  env.writable,
				Broker:    env.broker,
				Budget:    env.budget,
				Validate: func(ctx context.Context, _ ...string) error {
					return env.frame.Guard(ctx, env.keys, func() error { return nil })
				},
				SettlementStore: env.receipts,
				AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
				StepHook: func(ctx context.Context, step string) error {
					if step == "after_db_save:"+first {
						r, rErr := shell.Run(ctx, shell.Invocation{
							Args:        []string{env.roots[second], "INSERT INTO t VALUES(99,'concurrent')"},
							Broker:      env.broker,
							Budget:      env.budget,
							Stdout:      io.Discard,
							OperationID: "concurrent-second-root",
							AdmitWrite:  func(context.Context, shell.Write) error { return nil },
						})
						if rErr != nil || r.Status != 0 {
							return fmt.Errorf("concurrent write failed: %+v %w", r, rErr)
						}
					}
					return nil
				},
			}, nil
		}},
	})
	testutil.FailErr(t, "execute", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement || len(resp.Databases.RootOutcomes) != 2 {
		t.Fatalf("expected DatabasePartialSettlement with 2 roots, got %+v", resp.Databases)
	}
	stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
	refusal, obs := env.evaluateDelivery(t, code, stop)
	assertSuppressedDatabaseDelivery(t, stop.Code, refusal, obs)
	d := refusalDetails(t, refusal)
	if d["database_partial_settlement"] != true || d["database_commits"] != int64(1) || d["database_published_files"] != int64(0) || d["program_completed_effects"] != int64(1) || d["program_uncertain_effects"] != int64(0) || d["program_effects_final"] != true || d["database_restore_available"] != true {
		t.Fatalf("confirmed first-root commit facts lost in delivered refusal: %+v", d)
	}
	env.assertReplayRejectedAndRestoreWorks(t, first, resp.Databases.RootOutcomes[0])
}

func verifyFileConflictAfterSave(t *testing.T) {
	env := newSettlementStopEnv(t)
	first := env.order[0]
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "doc.txt"}
	_, err := env.memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target: target, BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true}, Bytes: []byte("v1"), Mode: 0o600, Create: true,
	})
	testutil.FailErr(t, "seed doc", err)
	code := fmt.Sprintf(`
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/%s')
db.execute("DELETE FROM t WHERE id=1")
db.commit()
db.close()
with open("/workspace/doc.txt", "r") as f:
    _ = f.read()
with open("/workspace/doc.txt", "w") as f:
    f.write("python-v2")
`, first)
	resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "prod-file-conflict",
		RawArgs:     map[string]any{"code": code},
		CallID:      "prod-file-conflict",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       env.memStore,
		RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement:  portablepython.SettlementOptions{Store: env.receipts},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
			return portablepython.Databases{
				Namespace: env.frame.Namespace(),
				Order:     env.order,
				Roots:     env.roots,
				Writable:  env.writable,
				Broker:    env.broker,
				Budget:    env.budget,
				Validate: func(ctx context.Context, _ ...string) error {
					return env.frame.Guard(ctx, env.keys, func() error { return nil })
				},
				SettlementStore: env.receipts,
				AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
				StepHook: func(ctx context.Context, step string) error {
					if step == "overlay_publish" {
						snap, _ := env.memStore.StatDocument(ctx, target)
						_, pErr := env.memStore.PublishWrite(ctx, pythondocuments.PublishWriteRequest{
							Target: target, BaseRevision: snap.Revision, Bytes: []byte("external-v2"), Mode: 0o600,
						})
						return pErr
					}
					return nil
				},
			}, nil
		}},
	})
	testutil.FailErr(t, "execute", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement || len(resp.Databases.RootOutcomes) != 1 {
		t.Fatalf("expected DatabasePartialSettlement with 1 root, got %+v", resp.Databases)
	}
	stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
	refusal, obs := env.evaluateDelivery(t, code, stop)
	assertSuppressedDatabaseDelivery(t, stop.Code, refusal, obs)
	d := refusalDetails(t, refusal)
	if d["database_partial_settlement"] != true || d["database_commits"] != int64(1) || d["database_kind"] != "file_conflict" || d["database_restore_available"] != true || d["database_overlay_pending"] == true || d["program_completed_effects"] != int64(1) || d["program_effects_final"] != true {
		t.Fatalf("confirmed commit/file-conflict facts unexpected in delivered refusal: %+v", d)
	}
	env.assertReplayRejectedAndRestoreWorks(t, first, resp.Databases.RootOutcomes[0])
}

func verifyInterruptionAfterSave(t *testing.T) {
	env := newSettlementStopEnv(t)
	first := env.order[0]
	code := fmt.Sprintf(`
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/%s')
db.execute("DELETE FROM t WHERE id=1")
db.commit()
db.close()
`, first)
	resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: "prod-interrupted",
		RawArgs:     map[string]any{"code": code},
		CallID:      "prod-interrupted",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Store:       env.memStore,
		RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}},
		Settlement:  portablepython.SettlementOptions{Store: env.receipts},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
			return portablepython.Databases{
				Namespace: env.frame.Namespace(),
				Order:     env.order,
				Roots:     env.roots,
				Writable:  env.writable,
				Broker:    env.broker,
				Budget:    env.budget,
				Validate: func(ctx context.Context, _ ...string) error {
					return env.frame.Guard(ctx, env.keys, func() error { return nil })
				},
				SettlementStore: env.receipts,
				AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
				StepHook: func(_ context.Context, step string) error {
					if step == "after_db_commit:"+first {
						return errors.New("simulated crash after commit")
					}
					return nil
				},
			}, nil
		}},
	})
	testutil.FailErr(t, "execute", err)
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseInterrupted || len(resp.Databases.RootOutcomes) != 1 {
		t.Fatalf("expected DatabaseInterrupted with 1 root, got %+v", resp.Databases)
	}
	stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
	refusal, obs := env.evaluateDelivery(t, code, stop)
	assertSuppressedDatabaseDelivery(t, stop.Code, refusal, obs)
	d := refusalDetails(t, refusal)
	if d["database_uncertain"] != true || d["database_commits"] != int64(1) || d["program_effects_final"] != false || d["program_completed_effects"] != int64(1) || d["program_uncertain_effects"] != int64(1) || d["database_restore_available"] != true {
		t.Fatalf("confirmed/uncertain facts lost on interruption: %+v", d)
	}
	env.assertReplayRejectedAndRestoreWorks(t, first, resp.Databases.RootOutcomes[0])
}
