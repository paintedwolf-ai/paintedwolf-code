package watchcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch"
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

// unscreened keeps text as it is.
func unscreened(_ context.Context, text string) (string, error) { return text, nil }

func newTestWatchPort(t *testing.T, snap queryengine.EvalSnapshot) (*EnginePort, *queryengine.Engine, *stubWatchEval) {
	t.Helper()
	database := testdbfixture.Open(t, "watches.db")
	for _, id := range []string{"s1", "s-other"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	eval := &stubWatchEval{snap: snap}
	retained := queryengine.NewSQLRetainedBodyStore(database, watch.RealClock{}, unscreened)
	store := queryengine.NewSQLStore(database, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(database, retained, nil)
	var port *EnginePort
	eng := queryengine.NewEngine(queryengine.Config{
		LiveRouteResolver: func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error) {
			if sub.Route.SessionID == port.Route.SessionID {
				return port.currentRoute(ctx)
			}
			return sub.Route, nil
		},
		BootID:      "boot-cmd",
		Catalog:     testWatchCatalog(),
		Evaluator:   eval,
		KeyProvider: stubWatchKey{},
		Store:       store,
		Arbiter:     arbiter,
	})
	port = &EnginePort{
		Engine:    eng,
		Arbiter:   arbiter,
		Route:     queryengine.RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"},
		RecordsDB: true,
	}
	return port, eng, eval
}

// step runs the evaluations whose turn it is to their end.
func step(t *testing.T, engine *queryengine.Engine) {
	t.Helper()
	var running sync.WaitGroup
	engine.StartEvaluations(t.Context(), &running)
	running.Wait()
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

// run parses and runs one of the two commands for port, as a program does.
func run(ctx context.Context, port Port, limit time.Duration, streams commandprogram.Streams, words ...string) (int, error) {
	builtins := Builtins{Port: port, Databases: sameAddress}
	if words[0] == "subscribe" {
		return 0, builtins.Subscribe(ctx, commandprogram.OperationRequest{Argv: argvFields(words...)}, streams)
	}
	parsed, refusal, err := queryengine.ParseWaitArgs(words[1:], true)
	if err := Refused(ctx, "wait", refusal, err); err != nil {
		return 0, err
	}
	return builtins.Wait(ctx, parsed, nil, limit, streams)
}

// A wait that names no database reads the session's records. Their address is no
// operand, which a program would have to be able to write.
func TestAWaitWithoutADatabaseReadsTheRecords(t *testing.T) {
	port, _, _ := newTestWatchPort(t, queryengine.EvalSnapshot{
		Columns: []string{"finding_id"}, Complete: true, Rows: []queryengine.Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("f1")}, Persistable: true}},
		Position: queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}},
	})
	builtins := Builtins{Port: port, Databases: func(operand string) (string, *toolrejection.ToolReject) {
		return "", toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": operand})
	}}
	const query = "SELECT finding_id FROM scan_findings"
	for _, words := range [][]string{{query}, {"--preview", query}, {"--change", query}} {
		parsed, refusal, err := queryengine.ParseWaitArgs(words, true)
		testutil.FailErr(t, "parse", Refused(t.Context(), "wait", refusal, err))
		parsed.Preview = parsed.Preview || parsed.Mode == sqlshape.ModeChange
		if _, err := builtins.Wait(t.Context(), parsed, nil, 0, commandprogram.Streams{}); err != nil {
			t.Errorf("wait %q: %v", words, err)
		}
	}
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

	var out bytes.Buffer
	res, err := run(ctx, port, 0, commandprogram.Streams{Output: &out}, "wait", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'")
	if err != nil || res != 0 {
		t.Fatalf("wait satisfied failed: status=%d err=%v", res, err)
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
	res, err = run(ctx, port, 0, commandprogram.Streams{Output: &out}, "wait", "--preview", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'")
	if err != nil || res != 0 {
		t.Fatalf("wait --preview failed: status=%d err=%v", res, err)
	}
	var prev queryengine.PreviewResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &prev); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if !prev.Admitted || prev.HoldsNow == nil || !*prev.HoldsNow {
		t.Fatalf("expected admitted preview holding now, got %+v", prev)
	}

	// 3. Refused `wait` (clock_dependent) returns WATCH_QUERY_UNWATCHABLE with structured reason.
	res, err = run(ctx, port, 0, commandprogram.Streams{}, "wait", "$db/records.db", "SELECT finding_id FROM scan_findings WHERE state = datetime('now')")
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
	res, err = run(ctx, port, 0, commandprogram.Streams{Output: &out}, "subscribe", "--repeat", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'")
	if err != nil || res != 0 {
		t.Fatalf("subscribe failed: status=%d err=%v", res, err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "w_") || lines[1] != "wait "+lines[0] {
		t.Fatalf("expected handle + 'wait <handle>', got %q", out.String())
	}
	handle := lines[0]
	sub, err := eng.AuthorizeHandle(ctx, port.Route, handle)
	testutil.FailErr(t, "find the subscription", err)
	if sub.State != queryengine.StateArmed {
		t.Fatalf("the subscription is %s, want armed", sub.State)
	}

	// Real control operations: pause, resume, deliver collect, and foreign-session refusal.
	out.Reset()
	res, err = run(ctx, port, 0, commandprogram.Streams{Output: &out}, "subscribe", "--pause", handle)
	if err != nil || res != 0 || !sub.Paused {
		t.Fatalf("subscribe --pause failed: status=%d err=%v state=%s", res, err, sub.State)
	}
	out.Reset()
	res, err = run(ctx, port, 0, commandprogram.Streams{Output: &out}, "subscribe", "--resume", handle)
	if err != nil || res != 0 || sub.State != queryengine.StateArmed {
		t.Fatalf("subscribe --resume failed: status=%d err=%v state=%s", res, err, sub.State)
	}
	out.Reset()
	res, err = run(ctx, port, 0, commandprogram.Streams{Output: &out}, "subscribe", "--deliver", "collect", handle)
	if err != nil || res != 0 || sub.DeliveryMode != "collect" {
		t.Fatalf("subscribe --deliver collect failed: status=%d err=%v mode=%s", res, err, sub.DeliveryMode)
	}
	// Foreign session cannot stop or wait on this handle.
	foreignPort := &EnginePort{
		Engine:    eng,
		Arbiter:   port.Arbiter,
		Route:     queryengine.RouteContext{ProjectID: "p1", SessionID: "s-other", OwnerID: "u-other", Role: "coordinator", VisibilityFingerprint: "vis-other"},
		RecordsDB: true,
	}
	if _, err := run(ctx, foreignPort, 0, commandprogram.Streams{}, "subscribe", "--stop", handle); err == nil {
		t.Fatalf("expected foreign session --stop to be rejected")
	}
	if _, err := run(ctx, foreignPort, 0, commandprogram.Streams{}, "wait", handle); err == nil {
		t.Fatalf("expected foreign session wait <handle> to be rejected")
	}
	// A malformed or past expiry is rejected.
	for _, expires := range []string{"banana", "2001-01-01T00:00:00Z"} {
		if _, err := run(ctx, port, 0, commandprogram.Streams{}, "subscribe", "--expires", expires, "$db/records.db", "SELECT finding_id FROM scan_findings"); err == nil {
			t.Fatalf("--expires %s was accepted", expires)
		}
	}

	out.Reset()
	res, err = run(ctx, port, 0, commandprogram.Streams{Output: &out}, "subscribe", "--stop", handle)
	if err != nil || res != 0 {
		t.Fatalf("subscribe --stop failed: status=%d err=%v", res, err)
	}
	if sub.State != queryengine.StateTerminal || sub.Terminal != queryengine.TerminalCanceled {
		t.Fatalf("expected terminal(canceled) after --stop, got %s(%s)", sub.State, sub.Terminal)
	}

	// 5. Sleep cap (`coordinator_max_sleep_ms`): unsatisfied `wait` exits 124 at cap!
	var errOut bytes.Buffer
	res, err = run(ctx, port, 25*time.Millisecond, commandprogram.Streams{Output: &out, Error: &errOut}, "wait", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'")
	if err != nil || res != 124 {
		t.Fatalf("expected exit 124 on sleep cap, got status=%d err=%v", res, err)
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
	_, err := run(t.Context(), port, 0, commandprogram.Streams{Output: &out}, "subscribe", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'")
	testutil.FailErr(t, "subscribe", err)
	handle, _, _ := strings.Cut(out.String(), "\n")
	wait := func() (int, error) {
		out.Reset()
		return run(t.Context(), port, 0, commandprogram.Streams{Output: &out}, "wait", handle)
	}

	eval.outage = errors.New("store busy")
	res, err := wait()
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.WatchResultUnreadable || out.Len() != 0 {
		t.Fatalf("a wait during an outage ends with %d, %v and prints %q", res, err, out.String())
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
