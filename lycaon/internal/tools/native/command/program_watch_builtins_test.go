package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

type stubWatchEval struct {
	snap queryengine.EvalSnapshot
	// answer replaces snap where the test's answers differ by statement or time.
	answer func(sql string) queryengine.EvalSnapshot
	// outage fails every check of what a stored query may read.
	outage error
}

func (s *stubWatchEval) Authorize(_ context.Context, _ queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	if s.outage != nil {
		return sqlshape.AuthorizerFacts{}, s.outage
	}
	reads := []sqlshape.AuthorizerRead{
		{Schema: "main", Relation: "scan_findings", Column: "finding_id"},
		{Schema: "main", Relation: "scan_findings", Column: "state"},
	}
	var funcs []string
	if strings.Contains(strings.ToLower(req.SQL), "datetime(") {
		funcs = append(funcs, "datetime")
	}
	return sqlshape.AuthorizerFacts{Compiled: true, Reads: reads, Functions: funcs}, nil
}

func (s *stubWatchEval) OpenWatermark(_ context.Context, _ queryengine.RouteContext, _ sqlshape.AnalyzeRequest, _ *sqlshape.Analysis) (queryengine.WatermarkSource, error) {
	return stubWatchMark{}, nil
}

type stubWatchMark struct{}

func (stubWatchMark) Close() error { return nil }

func (stubWatchMark) Read(_ context.Context) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	return queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}}, queryengine.OccurrenceWatermark{}, nil
}

func (s *stubWatchEval) Evaluate(_ context.Context, _ queryengine.RouteContext, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	if s.answer != nil {
		return s.answer(sub.Request.SQL), nil
	}
	return s.snap, nil
}

func (s *stubWatchEval) ValidateBasis(_ context.Context, _ queryengine.RouteContext, _ queryengine.EvalSnapshot) (bool, error) {
	return true, nil
}

func (s *stubWatchEval) CheckKnownKeys(_ context.Context, _ queryengine.RouteContext, _ sqlshape.AnalyzeRequest, _ *sqlshape.Analysis) (map[string]bool, error) {
	return nil, nil
}

type stubWatchKey struct{}

func (stubWatchKey) HostWatchKey(context.Context) ([]byte, error) {
	return []byte("0123456789abcdef0123456789abcdef"), nil
}

func testWatchCatalog() sqlshape.CatalogView {
	return queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
		Relations: []recordrelations.Relation{
			{
				Name:        "scan_findings",
				Database:    recordrelations.RecordsDatabase,
				Kind:        recordrelations.SandboxKind,
				Persistable: true,
				Columns:     []string{"finding_id", "state"},
				Watch: &recordrelations.Watch{
					Kind:          recordrelations.WatchKindState,
					RevisionScope: recordrelations.WatchScopeProject,
					RevisionInputs: []recordrelations.WatchRevisionInput{
						{Store: "main", Table: "scan_findings", Contract: recordrelations.WatchContractTransactional},
					},
					Keys: []recordrelations.WatchKey{
						{Columns: []string{"finding_id"}, Stability: recordrelations.WatchKeyStable, Disclosure: recordrelations.WatchKeyRetained},
					},
				},
			},
		},
	})
}

func newTestWatchPort(t *testing.T, snap queryengine.EvalSnapshot) (*EngineWatchPort, *queryengine.Engine, *stubWatchEval) {
	t.Helper()
	database := testdbfixture.Open(t, "watches.db")
	for _, id := range []string{"s1", "s-other"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	eval := &stubWatchEval{snap: snap}
	retained := queryengine.NewSQLRetainedBodyStore(database, nil, nil)
	store := queryengine.NewSQLStoreWithRetained(database, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(database, retained, nil)
	eng := queryengine.NewEngine(queryengine.Config{
		BootID:      "boot-cmd",
		Catalog:     testWatchCatalog(),
		Evaluator:   eval,
		KeyProvider: stubWatchKey{},
		Store:       store,
		Arbiter:     arbiter,
	})
	port := &EngineWatchPort{
		Engine:    eng,
		Arbiter:   arbiter,
		Route:     queryengine.RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"},
		RecordsDB: true,
	}
	return port, eng, eval
}

// sameAddress stands for a program whose operands are addresses already.
func sameAddress(operand string) (string, *toolrejection.ToolReject) { return operand, nil }

func argvFields(words ...string) commandprogram.Fields {
	out := make(commandprogram.Fields, len(words))
	for i, w := range words {
		out[i] = commandprogram.Field{Value: w}
	}
	return out
}

func TestWaitAndSubscribeBuiltinsEndToEnd(t *testing.T) {
	ctx := context.Background()

	// 1. Immediate satisfied `wait "$db/records.db" "SELECT ..."` prints envelope and exits 0.
	port, eng, eval := newTestWatchPort(t, queryengine.EvalSnapshot{
		Columns:  []string{"finding_id", "state"},
		Complete: true,
		Position: queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
		Rows: []queryengine.Row{{
			Values:      []sqlshape.ParamValue{sqlshape.TextParam("f1"), sqlshape.TextParam("open")},
			Persistable: true,
		}},
	})

	wb := waitBuiltin(nil, port, sameAddress, nil)
	sb := subscribeBuiltin(port, sameAddress)

	var out bytes.Buffer
	res, err := wb.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("wait", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'"),
	}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 {
		t.Fatalf("wait satisfied failed: status=%d err=%v", res.Status, err)
	}
	var env watchFire
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &env); err != nil {
		t.Fatalf("unmarshal wait stdout: %v (%s)", err, out.String())
	}
	if env.Reason != queryengine.DeliverySatisfied || !slices.Equal(env.Columns, []string{"finding_id", "state"}) || len(env.Rows) != 1 || len(env.Rows[0]) != 2 {
		t.Fatalf("a wait prints %s", out.String())
	}

	// 2. `wait --preview` prints structured PreviewResult and registers nothing.
	out.Reset()
	res, err = wb.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("wait", "--preview", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'"),
	}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 {
		t.Fatalf("wait --preview failed: status=%d err=%v", res.Status, err)
	}
	var prev queryengine.PreviewResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if !prev.Admitted || prev.HoldsNow == nil || !*prev.HoldsNow {
		t.Fatalf("expected admitted preview holding now, got %+v", prev)
	}

	// 3. Refused `wait` (clock_dependent) returns WATCH_QUERY_UNWATCHABLE with structured reason.
	res, err = wb.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("wait", "$db/records.db", "SELECT finding_id FROM scan_findings WHERE state = datetime('now')"),
	}, commandprogram.Streams{})
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.WatchQueryUnwatchable || reject.Data["reason"] != string(sqlshape.RefusalClockDependent) {
		t.Fatalf("expected WATCH_QUERY_UNWATCHABLE(clock_dependent), got res=%+v err=%v", res, err)
	}

	// 4. `subscribe` prints handle + `wait <handle>`, and `subscribe --stop <handle>` cancels it.
	eval.snap = queryengine.EvalSnapshot{
		Columns:  []string{"finding_id", "state"},
		Complete: true,
		Position: queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
	}
	out.Reset()
	res, err = sb.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("subscribe", "--repeat", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'"),
	}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 {
		t.Fatalf("subscribe failed: status=%d err=%v", res.Status, err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "w_") || lines[1] != "wait "+lines[0] {
		t.Fatalf("expected handle + 'wait <handle>', got %q", out.String())
	}
	handle := lines[0]
	sub, ok := eng.SubscriptionByHandle(handle)
	if !ok || sub.State != queryengine.StateArmed {
		t.Fatalf("expected armed subscription for %s, got ok=%v sub=%+v", handle, ok, sub)
	}

	// Real control operations: pause, resume, deliver collect, and foreign-session refusal.
	out.Reset()
	res, err = sb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--pause", handle)}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 || !sub.Paused {
		t.Fatalf("subscribe --pause failed: status=%d err=%v state=%s", res.Status, err, sub.State)
	}
	out.Reset()
	res, err = sb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--resume", handle)}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 || sub.State != queryengine.StateArmed {
		t.Fatalf("subscribe --resume failed: status=%d err=%v state=%s", res.Status, err, sub.State)
	}
	out.Reset()
	res, err = sb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--deliver", "collect", handle)}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 || sub.DeliveryMode != "collect" {
		t.Fatalf("subscribe --deliver collect failed: status=%d err=%v mode=%s", res.Status, err, sub.DeliveryMode)
	}
	// Foreign session cannot stop or wait on this handle.
	foreignPort := &EngineWatchPort{
		Engine:    eng,
		Arbiter:   port.Arbiter,
		Route:     queryengine.RouteContext{ProjectID: "p1", SessionID: "s-other", OwnerID: "u-other", Role: "coordinator", VisibilityFingerprint: "vis-other"},
		RecordsDB: true,
	}
	if _, err := subscribeBuiltin(foreignPort, sameAddress).Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--stop", handle)}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected foreign session --stop to be rejected")
	}
	if _, err := waitBuiltin(nil, foreignPort, sameAddress, nil).Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", handle)}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected foreign session wait <handle> to be rejected")
	}
	// Unsupported wait options and malformed expiry are rejected.
	if _, err := wb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "-f", "%1")}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected wait -f to be rejected")
	}
	if _, err := wb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "-p", "done_var", "%1")}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected wait -p to be rejected in host command program")
	}
	for _, expires := range []string{"banana", "2001-01-01T00:00:00Z"} {
		if _, err := sb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--expires", expires, "$db/records.db", "SELECT finding_id FROM scan_findings")}, commandprogram.Streams{}); err == nil {
			t.Fatalf("--expires %s was accepted", expires)
		}
	}

	out.Reset()
	res, err = sb.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("subscribe", "--stop", handle),
	}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 {
		t.Fatalf("subscribe --stop failed: status=%d err=%v", res.Status, err)
	}
	if sub.State != queryengine.StateTerminal || sub.Terminal != queryengine.TerminalCanceled {
		t.Fatalf("expected terminal(canceled) after --stop, got %s(%s)", sub.State, sub.Terminal)
	}

	// 5. Sleep cap (`coordinator_max_sleep_ms`): unsatisfied `wait` exits 124 at cap!
	wbCapped := waitBuiltin(nil, port, sameAddress, func(context.Context) time.Duration { return 25 * time.Millisecond })
	var errOut bytes.Buffer
	res, err = wbCapped.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("wait", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'"),
	}, commandprogram.Streams{Output: &out, Error: &errOut})
	if err != nil || res.Status != 124 {
		t.Fatalf("expected exit 124 on sleep cap, got status=%d err=%v", res.Status, err)
	}
	if !strings.Contains(errOut.String(), "coordinator_max_sleep_ms") {
		t.Fatalf("expected stderr to name coordinator_max_sleep_ms, got %q", errOut.String())
	}
}

// A subscription outlives a time in which its records cannot be read. A wait then
// says that it has no answer, and the result is there for the next one.
func TestAWaitDuringAnOutageKeepsTheResult(t *testing.T) {
	port, _, eval := newTestWatchPort(t, queryengine.EvalSnapshot{
		Columns:  []string{"finding_id", "state"},
		Complete: true,
		Position: queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
		Rows:     []queryengine.Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1"), sqlshape.TextParam("open")}, Persistable: true}},
	})
	var out bytes.Buffer
	_, err := subscribeBuiltin(port, sameAddress).Invoke(t.Context(), commandprogram.OperationRequest{
		Argv: argvFields("subscribe", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'"),
	}, commandprogram.Streams{Output: &out})
	testutil.FailErr(t, "subscribe", err)
	handle, _, _ := strings.Cut(out.String(), "\n")
	wait := func() (toolcontract.ProducerResult, error) {
		out.Reset()
		return waitBuiltin(nil, port, sameAddress, nil).Invoke(t.Context(), commandprogram.OperationRequest{Argv: argvFields("wait", handle)}, commandprogram.Streams{Output: &out})
	}

	eval.outage = errors.New("store busy")
	res, err := wait()
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.WatchResultUnreadable || res.EffectCertainty != toolcontract.EffectNone || out.Len() != 0 {
		t.Fatalf("a wait during an outage = %+v, %v, printed %q", res, err, out.String())
	}

	eval.outage = nil
	_, err = wait()
	testutil.FailErr(t, "wait after the outage", err)
	var fire watchFire
	testutil.FailErr(t, "decode "+out.String(), json.Unmarshal(out.Bytes(), &fire))
	if fire.Reason != queryengine.DeliverySatisfied || len(fire.Rows) != 1 {
		t.Fatalf("the wait after the outage printed %s", out.String())
	}
}

func TestSleepOperationRespectsMaxSleepCap(t *testing.T) {
	spec := toolcontract.CommandSpecification{Name: "sleep"}
	op := sleepOperation(spec, func(context.Context) time.Duration { return 10 * time.Millisecond })
	prepared, err := op.Prepare(context.Background(), nil, nil, commandprogram.OperationRequest{
		Argv: argvFields("sleep", "600"),
	})
	if err != nil {
		t.Fatalf("sleep Prepare failed: %v", err)
	}
	var errOut bytes.Buffer
	res, err := prepared.Invoke(context.Background(), tools.ToolContext{}, commandprogram.Streams{Error: &errOut})
	if err != nil || res.Status != 124 {
		t.Fatalf("expected sleep capped at 124, got status=%d err=%v", res.Status, err)
	}
	if !strings.Contains(errOut.String(), "coordinator_max_sleep_ms") {
		t.Fatalf("expected stderr to name coordinator_max_sleep_ms, got %q", errOut.String())
	}
}
