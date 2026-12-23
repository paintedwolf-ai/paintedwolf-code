package command

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	_ "modernc.org/sqlite"
)

type stubWatchEval struct {
	snap queryengine.EvalSnapshot
}

func (s *stubWatchEval) Authorize(_ context.Context, _ queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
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

func (stubWatchMark) Read(_ context.Context, _ *sql.Tx) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	return queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{{Store: "main", Table: "scan_findings"}: 1}}, queryengine.OccurrenceWatermark{}, nil
}

func (s *stubWatchEval) Evaluate(_ context.Context, _ queryengine.RouteContext, _ *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	return s.snap, nil
}

func (s *stubWatchEval) ValidateBasis(_ context.Context, _ queryengine.RouteContext, _ queryengine.EvalSnapshot) (bool, error) {
	return true, nil
}

func (s *stubWatchEval) RegisterObservedInterest(_ context.Context, _ string, _ []sqlshape.RevisionInput) (map[queryengine.StoreKey]int64, error) {
	return nil, nil
}

func (s *stubWatchEval) ReleaseObservedInterest(_ context.Context, _ string) error { return nil }

func (s *stubWatchEval) CheckKnownKeys(_ context.Context, _ queryengine.RouteContext, _ sqlshape.AnalyzeRequest, _ *sqlshape.Analysis) (map[string]bool, error) {
	return nil, nil
}

type stubWatchKey struct{}

func (stubWatchKey) HostWatchKey() ([]byte, error) {
	return []byte("0123456789abcdef0123456789abcdef"), nil
}

func openWatchBuiltinTestDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	ddl := `
CREATE TABLE watch_query_subscriptions (
    watch_id TEXT PRIMARY KEY, handle TEXT NOT NULL, invocation_id TEXT NOT NULL DEFAULT '',
    schedule_class TEXT NOT NULL, project_id TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '',
    owner_id TEXT NOT NULL DEFAULT '', role TEXT NOT NULL DEFAULT '', visibility_fingerprint TEXT NOT NULL DEFAULT '',
    workspace_id TEXT NOT NULL DEFAULT '', baseline_id TEXT NOT NULL DEFAULT '',
    included_results_json TEXT NOT NULL DEFAULT '[]', catalog_version INTEGER NOT NULL DEFAULT 0,
    sql_text TEXT NOT NULL, normalized_sql TEXT NOT NULL, database_operand TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL, params_json TEXT NOT NULL DEFAULT '[]', attached_json TEXT NOT NULL DEFAULT '{}',
    on_json TEXT NOT NULL DEFAULT '[]', keys_json TEXT NOT NULL DEFAULT '[]', since TEXT NOT NULL DEFAULT '',
    repeat INTEGER NOT NULL DEFAULT 0, delivery_mode TEXT NOT NULL DEFAULT 'wake', expires_at TEXT NOT NULL DEFAULT '',
    standing INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL, terminal_reason TEXT NOT NULL DEFAULT '',
    position_json TEXT NOT NULL DEFAULT '{}', complete INTEGER NOT NULL DEFAULT 0, armed INTEGER NOT NULL DEFAULT 1,
    multiset_json TEXT NOT NULL DEFAULT '{}', keyed_json TEXT NOT NULL DEFAULT '{}', result_digest TEXT NOT NULL DEFAULT '',
    occurrence_epoch TEXT NOT NULL DEFAULT '', examined_through INTEGER NOT NULL DEFAULT 0, delivered_through INTEGER NOT NULL DEFAULT 0,
    pending_occ_json TEXT NOT NULL DEFAULT '[]', consecutive_sql_failures INTEGER NOT NULL DEFAULT 0,
    contention_retry_idx INTEGER NOT NULL DEFAULT 0, anchor_time TEXT NOT NULL, last_eval_id INTEGER NOT NULL DEFAULT 0,
    last_boot_id TEXT NOT NULL DEFAULT '', pinned_count INTEGER NOT NULL DEFAULT 0,
    retention_counts_json TEXT NOT NULL DEFAULT '{}', presentation_reserved_id TEXT NOT NULL DEFAULT '',
    presentation_committed_id TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
CREATE TABLE watch_query_retrievals (
    handle TEXT PRIMARY KEY, watch_id TEXT NOT NULL, project_id TEXT NOT NULL, session_id TEXT NOT NULL,
    owner_id TEXT NOT NULL, role TEXT NOT NULL DEFAULT '', visibility_fingerprint TEXT NOT NULL DEFAULT '',
    persistable INTEGER NOT NULL, boot_id TEXT NOT NULL, rows_json TEXT NOT NULL DEFAULT '[]',
    pinned_count INTEGER NOT NULL DEFAULT 0, expires_at TEXT NOT NULL, consumed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE watch_query_pending_deliveries (
    presentation_id TEXT PRIMARY KEY, watch_id TEXT NOT NULL, envelope_json TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE TABLE watch_query_retained_bodies (
    handle TEXT PRIMARY KEY, watch_id TEXT NOT NULL, body_json TEXT NOT NULL, expires_at TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE TABLE watch_query_deliveries (
    id INTEGER PRIMARY KEY AUTOINCREMENT, presentation_id TEXT NOT NULL UNIQUE, watch_id TEXT NOT NULL,
    handle TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '', owner_id TEXT NOT NULL DEFAULT '',
    visibility_fingerprint TEXT NOT NULL DEFAULT '', envelope_json TEXT NOT NULL, claimed INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);
CREATE TABLE watch_wake_work (
    id INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL, table_name TEXT NOT NULL, revision INTEGER NOT NULL,
    advance_kind TEXT NOT NULL DEFAULT 'data', causal_watch_ids_json TEXT NOT NULL DEFAULT '[]', created_at TEXT NOT NULL
);`
	if _, err := database.ExecContext(t.Context(), ddl); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}
	return database
}

func newTestWatchPort(t *testing.T, snap queryengine.EvalSnapshot) (*EngineWatchPort, *queryengine.Engine, *stubWatchEval) {
	t.Helper()
	database := openWatchBuiltinTestDB(t)
	cat := queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{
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
	eval := &stubWatchEval{snap: snap}
	retained := queryengine.NewSQLRetainedBodyStore(database, nil, nil)
	store := queryengine.NewSQLStoreWithRetained(database, retained)
	arbiter := queryengine.NewSQLDeliveryArbiter(database, nil)
	eng := queryengine.NewEngine(queryengine.Config{
		BootID:        "boot-cmd",
		Catalog:       cat,
		Evaluator:     eval,
		KeyProvider:   stubWatchKey{},
		Store:         store,
		RetainedStore: retained,
		Arbiter:       arbiter,
	})
	port := &EngineWatchPort{
		Engine:    eng,
		Arbiter:   arbiter,
		Route:     queryengine.RouteContext{ProjectID: "p1", SessionID: "s1", OwnerID: "u1", Role: "coordinator", VisibilityFingerprint: "vis-1"},
		RecordsDB: true,
	}
	return port, eng, eval
}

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

	wb := waitBuiltin(nil, port, nil)
	sb := subscribeBuiltin(port)

	var out bytes.Buffer
	res, err := wb.Invoke(ctx, commandprogram.OperationRequest{
		Argv: argvFields("wait", "$db/records.db", "SELECT finding_id, state FROM scan_findings WHERE state = 'open'"),
	}, commandprogram.Streams{Output: &out})
	if err != nil || res.Status != 0 {
		t.Fatalf("wait satisfied failed: status=%d err=%v", res.Status, err)
	}
	var env queryengine.DeliveryEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &env); err != nil {
		t.Fatalf("unmarshal wait stdout: %v (%s)", err, out.String())
	}
	if env.Reason != queryengine.DeliverySatisfied || len(env.Rows) != 1 {
		t.Fatalf("expected DeliverySatisfied with 1 row, got reason=%s rows=%d", env.Reason, len(env.Rows))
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
	if reject == nil || reject.Code != "WATCH_QUERY_UNWATCHABLE" || reject.Data["reason"] != string(sqlshape.RefusalClockDependent) {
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
	if err != nil || res.Status != 0 || sub.State != queryengine.StatePaused {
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
	if _, err := subscribeBuiltin(foreignPort).Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--stop", handle)}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected foreign session --stop to be rejected")
	}
	if _, err := waitBuiltin(nil, foreignPort, nil).Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", handle)}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected foreign session wait <handle> to be rejected")
	}
	// Unsupported wait options and malformed expiry are rejected.
	if _, err := wb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "-f", "%1")}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected wait -f to be rejected")
	}
	if _, err := wb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "-p", "done_var", "%1")}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected wait -p to be rejected in host command program")
	}
	if _, err := sb.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("subscribe", "--expires", "banana", "$db/records.db", "SELECT finding_id FROM scan_findings")}, commandprogram.Streams{}); err == nil {
		t.Fatalf("expected malformed --expires to be rejected")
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
	wbCapped := waitBuiltin(nil, port, func(context.Context) time.Duration { return 25 * time.Millisecond })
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
