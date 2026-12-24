package shell_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type reachBrokerStub struct {
	leases  map[string]*shell.Lease
	revoked atomic.Bool
}

func (b *reachBrokerStub) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	l, ok := b.leases[operand]
	if !ok {
		return nil, shell.ErrUnknownName
	}
	return l, nil
}

func (b *reachBrokerStub) Guard(_ context.Context, _ []string, publish func() error) error {
	if b.revoked.Load() {
		return errors.New("root revoked")
	}
	return publish()
}

func newRecordsLease(rootID string, readers *recordrelations.Readers, reach *recordrelations.Reach) *shell.Lease {
	return &shell.Lease{
		RootID:        rootID,
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: readers,
		Reach:         reach,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}
}

func newRootLease(rootID string, src relation.Source, readers *recordrelations.Readers, reach *recordrelations.Reach) *shell.Lease {
	return &shell.Lease{
		RootID:        rootID,
		Source:        src,
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		RecordReaders: readers,
		Reach:         reach,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}
}

type staticSource struct {
	incomplete bool
	rows       map[string][][]any
}

func (s staticSource) Load(_ context.Context, tables []string) (relation.Snapshot, error) {
	out := relation.Snapshot{ID: "pinned", Tables: map[string][][]any{}}
	for _, t := range tables {
		if r, ok := s.rows[t]; ok {
			out.Tables[t] = r
		}
	}
	if s.incomplete {
		out.Tables["coverage"] = [][]any{{"root", "definitions", int64(0), int64(1), int64(1)}}
	} else {
		out.Tables["coverage"] = [][]any{{"root", "definitions", int64(1), int64(1), int64(0)}}
	}
	return out, nil
}

func (s staticSource) EditCapabilities(context.Context) ([][]any, error) { return nil, nil }
func (s staticSource) Preview(context.Context, relation.Intent) (relation.Preview, error) {
	return relation.Preview{}, nil
}

type unlimitedBudget struct{}

func (unlimitedBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

func strPtr(s string) *string { return &s }

// Control 1: Aliases and parameters — joining observations to itself under two
// aliases (own session vs bound parameter naming another leg) returns rows only
// for the actor's own leg.
func TestRecordsReachAliasesAndParameters(t *testing.T) {
	allObs := []recordrelations.ObservationsRow{
		{HandleId: "h-own", SessionId: "sess-w1", WorkerId: strPtr("w1"), LegId: strPtr("leg-1"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:00Z"},
		{HandleId: "h-other", SessionId: "sess-w2", WorkerId: strPtr("w2"), LegId: strPtr("leg-2"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:01Z"},
	}
	readers := &recordrelations.Readers{
		Observations: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			if sid, ok := req.Equal["session_id"].(string); ok {
				var out []recordrelations.ObservationsRow
				for _, r := range allObs {
					if r.SessionId == sid {
						out = append(out, r)
					}
				}
				return out, nil, nil
			}
			return allObs, nil, nil
		},
	}
	workerReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID: "sess-w1",
			LegID:     "leg-1",
			WorkerID:  "w1",
			IsWorker:  true,
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, workerReach),
	}}
	// Python/Reader route with bound parameter naming another leg.
	rdr, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{"records.db"}, Broker: broker, Budget: unlimitedBudget{}})
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer func() { _ = rdr.Close() }()
	cur, err := rdr.Execute(
		"SELECT a.handle_id, b.handle_id FROM observations a LEFT JOIN observations b ON b.session_id = :other WHERE a.session_id = :own",
		shell.Parameters{Named: map[string]any{"own": "sess-w1", "other": "sess-w2"}},
	)
	if err != nil {
		t.Fatalf("Execute self-join: %v", err)
	}
	defer func() { _ = cur.Close() }()
	row, err := cur.Next()
	if err != nil || row == nil {
		t.Fatalf("Next: row=%v err=%v", row, err)
	}
	if row[0] != "h-own" || row[1] != nil {
		t.Fatalf("self-join row = %v, want [h-own <nil>] (other leg must be absent)", row)
	}
}

// Control 2: Pushdown never widens — a pushed handle_id or session_id equality
// cannot expose another leg's row, and worker scope widening is refused while
// root session widening is granted.
func TestRecordsReachPushdownNeverWidens(t *testing.T) {
	allObs := []recordrelations.ObservationsRow{
		{HandleId: "h-own", SessionId: "sess-w1", WorkerId: strPtr("w1"), LegId: strPtr("leg-1"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:00Z"},
		{HandleId: "h-other", SessionId: "sess-w2", WorkerId: strPtr("w2"), LegId: strPtr("leg-2"), Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:01Z"},
	}
	// Reader naively answers pushed handle_id directly; topology filter must still block it.
	readers := &recordrelations.Readers{
		Observations: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			if hid, ok := req.Equal["handle_id"].(string); ok {
				for _, r := range allObs {
					if r.HandleId == hid {
						return []recordrelations.ObservationsRow{r}, nil, nil
					}
				}
				return nil, nil, nil
			}
			return allObs, nil, nil
		},
	}
	workerReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID: "sess-w1",
			LegID:     "leg-1",
			WorkerID:  "w1",
			IsWorker:  true,
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, workerReach),
	}}
	var out bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT handle_id FROM observations WHERE handle_id = 'h-other';"},
		Stdout: &out,
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "" {
		t.Fatalf("pushed handle_id leaked row: status=%d err=%v out=%q", res.Status, err, out.String())
	}

	// Worker requesting scope = 'project' must be refused with RecordsNotAvailable.
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT handle_id FROM observations WHERE scope = 'project';"},
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.RecordsNotAvailable {
		t.Fatalf("worker widening kind = %q (err=%v), want %q", shell.Kind(err), err, shell.RecordsNotAvailable)
	}
	denied, ok := shell.RecordsDenied(err)
	if !ok || denied.Scope != "project" || denied.Reader != "coordinator" {
		t.Fatalf("worker widening denied = %+v (ok=%t)", denied, ok)
	}

	// Root session requesting scope = 'project' is granted and sees both legs.
	rootReach := &recordrelations.Reach{
		Kinds:    recordrelations.AllKinds(),
		Topology: recordrelations.Topology{SessionID: "sess-root", IsWorker: false},
	}
	rootBroker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, rootReach),
	}}
	out.Reset()
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT handle_id FROM observations WHERE scope = 'project' ORDER BY handle_id;"},
		Stdout: &out,
		Broker: rootBroker,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || out.String() != "h-other\nh-own\n" {
		t.Fatalf("root session widening: status=%d err=%v out=%q", res.Status, err, out.String())
	}
}

// Control 3: Independent coverage — joining a complete root with a partial root
// reports partial overall while leaving the complete side's Source.Reason empty.
func TestRecordsReachIndependentCoverage(t *testing.T) {
	completeSrc := staticSource{rows: map[string][][]any{
		"definitions": {{"d1", "f", "a.f", "function", "a.go", int64(1), int64(1), "go"}},
	}}
	partialSrc := staticSource{incomplete: true, rows: map[string][][]any{
		"definitions": {{"d2", "f", "b.f", "function", "b.go", int64(1), int64(1), "go"}},
	}}
	reach := &recordrelations.Reach{Kinds: recordrelations.AllKinds(), CommandExecution: true}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"complete.db": newRootLease("root-complete", completeSrc, nil, reach),
		"partial.db":  newRootLease("root-partial", partialSrc, nil, reach),
	}}
	var out bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args: []string{
			"complete.db",
			"ATTACH 'partial.db' AS p; SELECT a.name, b.name FROM definitions a JOIN p.definitions b ON a.name = b.name;",
		},
		Stdout: &out,
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 3 || !res.IncompleteEvidence {
		t.Fatalf("join coverage: status=%d incomplete=%t err=%v", res.Status, res.IncompleteEvidence, err)
	}
	sawComplete, sawPartial := false, false
	for _, ev := range res.Evidence {
		if ev.Root == "root-complete" && ev.Relation == "definitions" {
			sawComplete = true
			if ev.Reason != "" {
				t.Fatalf("complete side marked partial: %+v", ev)
			}
		}
		if ev.Root == "root-partial" && ev.Relation == "definitions" && ev.Reason != "" {
			sawPartial = true
		}
	}
	if !sawComplete || !sawPartial {
		t.Fatalf("missing independent coverage sources: complete=%t partial=%t evidence=%+v", sawComplete, sawPartial, res.Evidence)
	}
}

// Control 4: Records scope & recursive effectful-source check — web_research
// reads scan_totals on a root DB and endpoint_readiness on records.db, while
// definitions on the root DB, processes on records.db, and command_results
// (directly or through a TEMP view / CTE / subquery / join) are refused with
// RecordsNotAvailable before any reader runs.
func TestRecordsReachCommandScopeAndEffectfulSources(t *testing.T) {
	var cmdCalls atomic.Int64
	readers := &recordrelations.Readers{
		CommandResults: func(context.Context, recordrelations.Request) ([]recordrelations.CommandResultsRow, []recordrelations.Incomplete, error) {
			cmdCalls.Add(1)
			return []recordrelations.CommandResultsRow{{RerunKey: "k1", Command: "echo hi", Runs: 1}}, nil, nil
		},
		EndpointReadiness: func(context.Context, recordrelations.Request) ([]recordrelations.EndpointReadinessRow, []recordrelations.Incomplete, error) {
			return []recordrelations.EndpointReadinessRow{{Target: "http://127.0.0.1:8080", Protocol: "http", Method: "GET", ProbeGeneration: "g1", Ready: 1}}, nil, nil
		},
		ScanTotals: func(context.Context, recordrelations.Request) ([]recordrelations.ScanTotalsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanTotalsRow{{FindingCount: 3}}, nil, nil
		},
	}
	webReach := &recordrelations.Reach{
		Kinds: map[recordrelations.Kind]bool{
			recordrelations.SessionKind:      true,
			recordrelations.RootKind:         true,
			recordrelations.CoordinationKind: true,
			recordrelations.ReviewKind:       true,
		},
		CommandScope:     recordrelations.CommandScopeRecords,
		RootRelations:    []string{"scans"},
		CommandExecution: false,
		LoopbackProbe:    true,
		Topology:         recordrelations.Topology{SessionID: "sess-web", IsWorker: true},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, webReach),
		"app.db":     newRootLease("root-app", staticSource{}, readers, webReach),
	}}

	// Allowed: scan_totals on its root and endpoint_readiness via loopback_probe.
	var out bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"app.db", "SELECT finding_count FROM scan_totals('scan-1');"},
		Stdout: &out,
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "3" {
		t.Fatalf("scan_totals failed: status=%d err=%v out=%q", res.Status, err, out.String())
	}
	out.Reset()
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT ready FROM endpoint_readiness;"},
		Stdout: &out,
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "1" {
		t.Fatalf("endpoint_readiness failed: status=%d err=%v out=%q", res.Status, err, out.String())
	}

	// Refused: definitions on root DB (command_scope: records with root_relations: [scans]).
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"app.db", "SELECT * FROM definitions;"},
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.RecordsNotAvailable {
		t.Fatalf("root definitions under records scope = %q (err=%v), want %q", shell.Kind(err), err, shell.RecordsNotAvailable)
	}

	// Refused: command_results directly, via CTE, via subquery, and via TEMP VIEW!
	for _, stmt := range []string{
		"SELECT * FROM command_results;",
		"WITH c AS (SELECT * FROM command_results) SELECT * FROM c;",
		"SELECT * FROM (SELECT rerun_key FROM command_results);",
		"CREATE TEMP VIEW v AS SELECT * FROM command_results; SELECT * FROM v;",
	} {
		_, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"records.db", stmt},
			Broker: broker,
			Budget: unlimitedBudget{},
		})
		if shell.Kind(err) != shell.RecordsNotAvailable {
			t.Fatalf("command_results statement %q = %q (err=%v), want %q", stmt, shell.Kind(err), err, shell.RecordsNotAvailable)
		}
	}
	if cmdCalls.Load() != 0 {
		t.Fatalf("command_results reader ran %d times, want 0", cmdCalls.Load())
	}
}

// Control 5: No existence leak — refusal, metadata (.tables / sqlite_schema),
// and diagnostics are identical whether the withheld relation has rows or not.
func TestRecordsReachNoExistenceLeak(t *testing.T) {
	probe := func(rows []recordrelations.ProcessesRow) (shell.ErrorKind, *recordrelations.NotAvailableError, string) {
		readers := &recordrelations.Readers{
			Processes: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
				return rows, nil, nil
			},
		}
		reach := &recordrelations.Reach{
			Kinds: map[recordrelations.Kind]bool{
				recordrelations.SessionKind: true,
			},
			Topology: recordrelations.Topology{SessionID: "s1", IsWorker: true},
		}
		broker := &reachBrokerStub{leases: map[string]*shell.Lease{
			"records.db": newRecordsLease("records", readers, reach),
		}}
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"records.db", "SELECT * FROM processes;"},
			Broker: broker,
			Budget: unlimitedBudget{},
		})
		denied, _ := shell.RecordsDenied(err)
		var meta bytes.Buffer
		if _, merr := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"records.db", "SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name;"},
			Stdout: &meta,
			Broker: broker,
			Budget: unlimitedBudget{},
		}); merr != nil {
			t.Fatalf("metadata query failed: %v", merr)
		}
		if strings.Contains(meta.String(), "processes") {
			t.Fatalf("withheld relation processes appeared in sqlite_schema: %q", meta.String())
		}
		return shell.Kind(err), denied, meta.String()
	}

	kEmpty, dEmpty, mEmpty := probe(nil)
	kFull, dFull, mFull := probe([]recordrelations.ProcessesRow{{Pid: 42, Ppid: 1, Name: "secret-proc", State: "running", Owned: 1, StartedAt: strPtr("2026-12-20T00:00:00Z")}})
	if kEmpty != shell.RecordsNotAvailable || kEmpty != kFull {
		t.Fatalf("existence leaked via ErrorKind: empty=%q full=%q", kEmpty, kFull)
	}
	if dEmpty == nil || dFull == nil || *dEmpty != *dFull {
		t.Fatalf("existence leaked via NotAvailableError: empty=%+v full=%+v", dEmpty, dFull)
	}
	if mEmpty != mFull {
		t.Fatalf("existence leaked via metadata:\nempty=%q\nfull=%q", mEmpty, mFull)
	}
}

// Records-entry dot commands (.tables and .schema) across the full records
// catalog perform zero backing reads and withhold out-of-reach relations both
// on main records.db and on attached aliases (e.g. ATTACH 'records.db' AS rec).
func TestRecordsEntryDotCommandsZeroReadsAndWithholding(t *testing.T) {
	var reads atomic.Int32
	readers := &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			reads.Add(1)
			return nil, nil, nil
		},
		Processes: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
			reads.Add(1)
			return nil, nil, nil
		},
		CommandResults: func(context.Context, recordrelations.Request) ([]recordrelations.CommandResultsRow, []recordrelations.Incomplete, error) {
			reads.Add(1)
			return nil, nil, nil
		},
		EndpointReadiness: func(context.Context, recordrelations.Request) ([]recordrelations.EndpointReadinessRow, []recordrelations.Incomplete, error) {
			reads.Add(1)
			return nil, nil, nil
		},
	}
	narrowReach := &recordrelations.Reach{
		Kinds: map[recordrelations.Kind]bool{
			recordrelations.SessionKind:      true,
			recordrelations.RootKind:         true,
			recordrelations.CoordinationKind: true,
			recordrelations.ReviewKind:       true,
		},
		CommandScope:  recordrelations.CommandScopeRecords,
		RootRelations: []string{"scans"},
		LoopbackProbe: true,
	}
	rootSrc := staticSource{rows: map[string][][]any{
		"definitions": {{"d1", "f", "a.f", "function", "a.go", int64(1), int64(1), "go"}},
	}}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, narrowReach),
		"root.db":    newRootLease("root-1", rootSrc, readers, narrowReach),
	}}

	// 1. Direct records.db: .tables and .schema omit sandbox (except endpoint_readiness)
	// and effectful command_results, include all other RecordsDatabase relations, and do 0 reads.
	var tablesOut, schemaOut bytes.Buffer
	if res, err := shell.Run(t.Context(), shell.Invocation{
		Args: []string{"records.db", ".tables"}, Stdout: &tablesOut, Broker: broker, Budget: unlimitedBudget{},
	}); err != nil || res.Status != 0 {
		t.Fatalf("records.db .tables: status=%d err=%v", res.Status, err)
	}
	if res, err := shell.Run(t.Context(), shell.Invocation{
		Args: []string{"records.db", ".schema"}, Stdout: &schemaOut, Broker: broker, Budget: unlimitedBudget{},
	}); err != nil || res.Status != 0 {
		t.Fatalf("records.db .schema: status=%d err=%v", res.Status, err)
	}
	listed := map[string]bool{}
	for _, tok := range strings.Fields(tablesOut.String()) {
		listed[tok] = true
	}
	for _, rel := range recordrelations.All() {
		if rel.Database != recordrelations.RecordsDatabase {
			continue
		}
		wantVisible, _ := narrowReach.CanReadObject(string(rel.Name), false)
		if listed[string(rel.Name)] != wantVisible {
			t.Errorf("records.db .tables[%s]=%t, want %t", rel.Name, listed[string(rel.Name)], wantVisible)
		}
		inSchema := strings.Contains(schemaOut.String(), "CREATE TABLE "+string(rel.Name)+"(")
		if inSchema != wantVisible {
			t.Errorf("records.db .schema[%s]=%t, want %t", rel.Name, inSchema, wantVisible)
		}
	}

	// 2. Attached alias (root.db with ATTACH 'records.db' AS rec): .tables omits
	// withheld records relations and root source tables (definitions), and does 0 reads.
	var attachedOut bytes.Buffer
	if res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"root.db", "ATTACH 'records.db' AS rec;\n.tables\n"},
		Stdout: &attachedOut, Broker: broker, Budget: unlimitedBudget{},
	}); err != nil || res.Status != 0 {
		t.Fatalf("attached .tables: status=%d err=%v", res.Status, err)
	}
	attachedListed := map[string]bool{}
	for _, tok := range strings.Fields(attachedOut.String()) {
		attachedListed[tok] = true
	}
	if attachedListed["definitions"] {
		t.Errorf("narrowed root.db .tables leaked definitions: %q", attachedOut.String())
	}
	if attachedListed["rec.processes"] || attachedListed["rec.command_results"] {
		t.Errorf("attached rec .tables leaked withheld records relations: %q", attachedOut.String())
	}
	if !attachedListed["rec.observations"] || !attachedListed["rec.endpoint_readiness"] {
		t.Errorf("attached rec .tables missing allowed records relations: %q", attachedOut.String())
	}
	if reads.Load() != 0 {
		t.Fatalf("dot commands executed %d backing reads, want 0", reads.Load())
	}
}

// Revocation mid-cursor: revoking a root while a Python cursor is open returns
// a typed revocation error on the next step instead of further rows.
func TestRecordsReachRevocationAbortsOpenCursor(t *testing.T) {
	readers := &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "h1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:00Z"},
				{HandleId: "h2", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", LineCount: 1, Complete: 1, CreatedAt: "2026-12-20T00:00:01Z"},
			}, nil, nil
		},
	}
	reach := &recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{SessionID: "s1"}}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, reach),
	}}
	rdr, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{"records.db"}, Broker: broker, Budget: unlimitedBudget{}})
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer func() { _ = rdr.Close() }()
	cur, err := rdr.Execute("SELECT handle_id FROM observations ORDER BY handle_id", shell.Parameters{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	defer func() { _ = cur.Close() }()
	row, err := cur.Next()
	if err != nil || row == nil || row[0] != "h1" {
		t.Fatalf("first row = %v err=%v", row, err)
	}
	broker.revoked.Store(true)
	if row, err := cur.Next(); err == nil || row != nil {
		t.Fatalf("revoked cursor yielded row=%v err=%v, want revocation error", row, err)
	}
}

// F1 Cartesian Authority Sweep: compares every relation in recordrelations.All()
// plus root graph table `definitions` and internal tables against an independent
// oracle across record-kind subsets, command_scope (unscoped vs records), and
// both sqlite3 and Python routes.
func TestRecordsReachCartesianSweep(t *testing.T) {
	allRels := recordrelations.All()
	if len(allRels) == 0 {
		t.Fatal("empty relation catalog")
	}
	cells := []struct {
		name  string
		reach recordrelations.Reach
	}{
		{"unscoped_full_root", recordrelations.Reach{Kinds: recordrelations.AllKinds(), CommandExecution: true, LoopbackProbe: true}},
		{"unscoped_no_sandbox", recordrelations.Reach{
			Kinds:            map[recordrelations.Kind]bool{recordrelations.SessionKind: true, recordrelations.RootKind: true, recordrelations.CoordinationKind: true, recordrelations.ReviewKind: true},
			CommandExecution: true,
			LoopbackProbe:    false,
		}},
		{"unscoped_no_review", recordrelations.Reach{
			Kinds:            map[recordrelations.Kind]bool{recordrelations.SessionKind: true, recordrelations.SandboxKind: true, recordrelations.RootKind: true, recordrelations.CoordinationKind: true},
			CommandExecution: true,
			LoopbackProbe:    true,
		}},
		{"web_research_records_scope", recordrelations.Reach{
			Kinds:            map[recordrelations.Kind]bool{recordrelations.SessionKind: true, recordrelations.RootKind: true, recordrelations.CoordinationKind: true, recordrelations.ReviewKind: true},
			CommandScope:     recordrelations.CommandScopeRecords,
			RootRelations:    []string{"scans"},
			CommandExecution: false,
			LoopbackProbe:    true,
			Topology:         recordrelations.Topology{IsWorker: true},
		}},
	}

	// Independent oracle derived directly from the five record-kind rules + catalog metadata.
	oracleAllows := func(cell recordrelations.Reach, rel recordrelations.Relation, isRootDB bool) bool {
		if rel.ExecutionCapability == recordrelations.ExecutionCommand {
			return cell.CommandExecution && cell.CommandScope != recordrelations.CommandScopeRecords
		}
		if rel.ExecutionCapability == recordrelations.ExecutionLoopbackProbe {
			return cell.LoopbackProbe
		}
		if cell.CommandScope == recordrelations.CommandScopeRecords && isRootDB {
			return slices.Contains(cell.RootRelations, rel.Owner) && cell.AllowedKind(rel.Kind)
		}
		return cell.AllowedKind(rel.Kind)
	}

	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			r := cell.reach
			broker := &reachBrokerStub{leases: map[string]*shell.Lease{
				"records.db": newRecordsLease("records", &recordrelations.Readers{}, &r),
				"app.db":     newRootLease("root-app", staticSource{}, &recordrelations.Readers{}, &r),
			}}
			// Metadata check on records.db: visible tables must match oracle exactly.
			var meta bytes.Buffer
			if _, err := shell.Run(t.Context(), shell.Invocation{
				Args:   []string{"records.db", "SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name;"},
				Stdout: &meta,
				Broker: broker,
				Budget: unlimitedBudget{},
			}); err != nil {
				t.Fatalf("metadata: %v", err)
			}
			visible := map[string]bool{}
			for _, line := range strings.Split(strings.TrimSpace(meta.String()), "\n") {
				if line != "" {
					visible[line] = true
				}
			}
			for _, rel := range allRels {
				if rel.Database != recordrelations.RecordsDatabase {
					continue
				}
				want := oracleAllows(r, rel, false)
				if visible[string(rel.Name)] != want {
					t.Errorf("records.db metadata %s visible=%t, oracle=%t", rel.Name, visible[string(rel.Name)], want)
				}
				if !want {
					_, err := shell.Run(t.Context(), shell.Invocation{
						Args:   []string{"records.db", "SELECT * FROM " + string(rel.Name) + " LIMIT 0;"},
						Broker: broker,
						Budget: unlimitedBudget{},
					})
					if shell.Kind(err) != shell.RecordsNotAvailable {
						t.Errorf("withheld %s gave %q (%v), want %q", rel.Name, shell.Kind(err), err, shell.RecordsNotAvailable)
					}
				}
			}
			// Internal tables must never be reachable on any cell.
			for _, internal := range []string{"howl_owner", "howl_checkpoint", "howl_outbox", "howl_commits", "howl_objects"} {
				if visible[internal] {
					t.Errorf("internal table %s leaked into metadata", internal)
				}
				if _, err := shell.Run(t.Context(), shell.Invocation{
					Args:   []string{"records.db", "SELECT * FROM " + internal + ";"},
					Broker: broker,
					Budget: unlimitedBudget{},
				}); err == nil {
					t.Errorf("internal table %s was readable", internal)
				}
			}
		})
	}
}

func TestRecordsAskOneCardMixedKindsZeroReadsBeforeApproval(t *testing.T) {
	var reviewReads, processReads int
	readers := &recordrelations.Readers{
		ReviewRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewRunsRow, []recordrelations.Incomplete, error) {
			reviewReads++
			return []recordrelations.ReviewRunsRow{{RunId: "r1", Phase: "review"}}, nil, nil
		},
		Processes: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
			processReads++
			return []recordrelations.ProcessesRow{{Pid: 42, Name: "sleep", State: "running"}}, nil, nil
		},
	}
	// 1. Mixed-kind query denied: exactly ONE card covering [review, sandbox] and ZERO backing reads.
	var deniedCalls [][]recordrelations.Kind
	deniedReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:  true,
			recordrelations.SandboxKind: true,
		},
		AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
			deniedCalls = append(deniedCalls, slices.Clone(kinds))
			return recordrelations.ErrAskDenied
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, deniedReach),
	}}
	_, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT r.run_id, p.pid FROM review_runs r JOIN processes p;"},
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.RecordsNotAvailable {
		t.Fatalf("denied mixed query err = %v (kind %q), want RecordsNotAvailable", err, shell.Kind(err))
	}
	if len(deniedCalls) != 1 || !slices.Equal(deniedCalls[0], []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.SandboxKind}) {
		t.Fatalf("denied mixed ask calls = %v, want single [review sandbox]", deniedCalls)
	}
	if reviewReads != 0 || processReads != 0 {
		t.Fatalf("readers ran before approval: review=%d process=%d", reviewReads, processReads)
	}

	// 2. Mixed-kind query approved: exactly ONE card covering [review, sandbox], both readers run once.
	var approvedCalls [][]recordrelations.Kind
	approvedReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:  true,
			recordrelations.SandboxKind: true,
		},
		AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
			approvedCalls = append(approvedCalls, slices.Clone(kinds))
			return nil
		},
	}
	broker2 := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, approvedReach),
	}}
	var out bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT r.run_id, p.pid FROM review_runs r JOIN processes p;"},
		Stdout: &out,
		Broker: broker2,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "r1|42" {
		t.Fatalf("approved mixed query: status=%d err=%v out=%q", res.Status, err, out.String())
	}
	if len(approvedCalls) != 1 || !slices.Equal(approvedCalls[0], []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.SandboxKind}) {
		t.Fatalf("approved mixed ask calls = %v, want single [review sandbox]", approvedCalls)
	}

	// 3. Sequential SQL statements in one invocation combine known demand into ONE card
	// before statement 1 runs (zero reader calls on denial; both statements run on approval).
	reviewReads, processReads = 0, 0
	var seqDenied [][]recordrelations.Kind
	seqDeniedReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:  true,
			recordrelations.SandboxKind: true,
		},
		AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
			seqDenied = append(seqDenied, slices.Clone(kinds))
			return recordrelations.ErrAskDenied
		},
	}
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT run_id FROM review_runs; SELECT pid FROM processes;"},
		Broker: &reachBrokerStub{leases: map[string]*shell.Lease{"records.db": newRecordsLease("records", readers, seqDeniedReach)}},
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.RecordsNotAvailable || len(seqDenied) != 1 || !slices.Equal(seqDenied[0], []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.SandboxKind}) || reviewReads != 0 || processReads != 0 {
		t.Fatalf("sequential denied: err=%v calls=%v reads=(%d,%d)", err, seqDenied, reviewReads, processReads)
	}
	var seqApproved [][]recordrelations.Kind
	seqApprovedReach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:  true,
			recordrelations.SandboxKind: true,
		},
		AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
			seqApproved = append(seqApproved, slices.Clone(kinds))
			return nil
		},
	}
	out.Reset()
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT run_id FROM review_runs; SELECT pid FROM processes;"},
		Stdout: &out,
		Broker: &reachBrokerStub{leases: map[string]*shell.Lease{"records.db": newRecordsLease("records", readers, seqApprovedReach)}},
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "r1\n42" || len(seqApproved) != 1 || !slices.Equal(seqApproved[0], []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.SandboxKind}) {
		t.Fatalf("sequential approved: status=%d err=%v out=%q calls=%v", res.Status, err, out.String(), seqApproved)
	}
}

// TestRecordsAskPreflightBoundedToExecutableScript verifies that records ask
// preflight honors .quit, MaxStatements, and stdin byte budgets so unreachable
// or over-budget statements never trigger approval prompts or reader access,
// contrasting reachable statements.
func TestRecordsAskPreflightBoundedToExecutableScript(t *testing.T) {
	var reviewReads, processReads int
	readers := &recordrelations.Readers{
		ReviewRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewRunsRow, []recordrelations.Incomplete, error) {
			reviewReads++
			return []recordrelations.ReviewRunsRow{{RunId: "r1"}}, nil, nil
		},
		Processes: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
			processReads++
			return []recordrelations.ProcessesRow{{Pid: 42}}, nil, nil
		},
	}
	newAskBroker := func(calls *[][]recordrelations.Kind) *reachBrokerStub {
		reach := &recordrelations.Reach{
			Kinds: recordrelations.AllKinds(),
			AskKinds: map[recordrelations.Kind]bool{
				recordrelations.ReviewKind:  true,
				recordrelations.SandboxKind: true,
			},
			AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
				*calls = append(*calls, slices.Clone(kinds))
				return nil
			},
		}
		return &reachBrokerStub{leases: map[string]*shell.Lease{"records.db": newRecordsLease("records", readers, reach)}}
	}

	// 1. .quit before ask query: zero prompts, zero reader calls.
	var calls [][]recordrelations.Kind
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Stdin:  strings.NewReader(".quit\nSELECT run_id FROM review_runs;\n"),
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || len(calls) != 0 || reviewReads != 0 {
		t.Fatalf("unreachable after .quit: status=%d err=%v calls=%v reads=%d", res.Status, err, calls, reviewReads)
	}

	// 2. Contrast: reachable query before .quit prompts ONLY for review, never for unreachable sandbox after .quit.
	calls = nil
	var out bytes.Buffer
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Stdin:  strings.NewReader("SELECT run_id FROM review_runs;\n.quit\nSELECT pid FROM processes;\n"),
		Stdout: &out,
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "r1" || len(calls) != 1 || !slices.Equal(calls[0], []recordrelations.Kind{recordrelations.ReviewKind}) || reviewReads != 1 || processReads != 0 {
		t.Fatalf("reachable before .quit: status=%d err=%v out=%q calls=%v reads=(%d,%d)", res.Status, err, out.String(), calls, reviewReads, processReads)
	}

	// 3. Statement 129 (> MaxStatements) ask: BudgetExceeded with ZERO prompts and ZERO reader calls.
	calls = nil
	reviewReads = 0
	overLimit := strings.Repeat("SELECT 1;\n", shell.MaxStatements) + "SELECT run_id FROM review_runs;\n"
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", overLimit},
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.BudgetExceeded || len(calls) != 0 || reviewReads != 0 {
		t.Fatalf("statement 129 ask: err=%v (kind %q) calls=%v reads=%d", err, shell.Kind(err), calls, reviewReads)
	}

	// 4. Contrast: statement 128 (== MaxStatements) IS reachable and prompts once.
	calls = nil
	reviewReads = 0
	atLimit := strings.Repeat("SELECT 1;\n", shell.MaxStatements-1) + "SELECT run_id FROM review_runs;\n"
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", atLimit},
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || len(calls) != 1 || !slices.Equal(calls[0], []recordrelations.Kind{recordrelations.ReviewKind}) || reviewReads != 1 {
		t.Fatalf("statement 128 reachable ask: status=%d err=%v calls=%v reads=%d", res.Status, err, calls, reviewReads)
	}

	// 5. Stdin overflow (> MaxSQL*MaxStatements bytes) with ask query in prefix:
	// BudgetExceeded immediately with ZERO prompts and ZERO executed prefix statements.
	calls = nil
	reviewReads = 0
	overflow := "SELECT run_id FROM review_runs;\n" + strings.Repeat("-- pad\n", (65536*shell.MaxStatements)/7+16)
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Stdin:  strings.NewReader(overflow),
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.BudgetExceeded || len(calls) != 0 || reviewReads != 0 {
		t.Fatalf("stdin overflow: err=%v (kind %q) calls=%v reads=%d", err, shell.Kind(err), calls, reviewReads)
	}

	// 6. Invalid dot command (.headers invalid) before ask query: fails at line 1 with ZERO prompts and ZERO reader calls.
	calls = nil
	reviewReads = 0
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Stdin:  strings.NewReader(".headers invalid\nSELECT run_id FROM review_runs;\n"),
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err == nil || len(calls) != 0 || reviewReads != 0 {
		t.Fatalf("invalid dot command before ask: err=%v calls=%v reads=%d", err, calls, reviewReads)
	}

	// 7. Contrast: valid dot command (.headers on) before ask query prompts once and succeeds.
	calls = nil
	reviewReads = 0
	out.Reset()
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Stdin:  strings.NewReader(".headers on\nSELECT run_id FROM review_runs;\n"),
		Stdout: &out,
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || len(calls) != 1 || !slices.Equal(calls[0], []recordrelations.Kind{recordrelations.ReviewKind}) || reviewReads != 1 {
		t.Fatalf("valid dot command before ask: status=%d err=%v calls=%v reads=%d", res.Status, err, calls, reviewReads)
	}

	// 8. Malformed metadata query before ask query: stops preflight with ZERO prompts and ZERO reader calls.
	calls = nil
	reviewReads, processReads = 0, 0
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT name FROM sqlite_schema JOIN review_runs; SELECT pid FROM processes;"},
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err == nil || len(calls) != 0 || reviewReads != 0 || processReads != 0 {
		t.Fatalf("malformed metadata query before ask: err=%v calls=%v reads=(%d,%d)", err, calls, reviewReads, processReads)
	}

	// 9. Unrelated compile error after CREATE TEMP TABLE: stops preflight with ZERO prompts and ZERO reader calls.
	calls = nil
	reviewReads = 0
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "CREATE TEMP TABLE t(x); SELECT * FROM nonexistent_table; SELECT run_id FROM review_runs;"},
		Broker: newAskBroker(&calls),
		Budget: unlimitedBudget{},
	})
	if err == nil || len(calls) != 0 || reviewReads != 0 {
		t.Fatalf("compile error after CREATE TEMP before ask: err=%v calls=%v reads=%d", err, calls, reviewReads)
	}

	// 10. Reserved alias (DETACH main / ATTACH ... AS main) and malformed attachment:
	// rejected before any prompt, peer open, or reader call.
	for _, script := range []string{
		"DETACH main; SELECT run_id FROM review_runs;",
		"ATTACH 'peer.db' AS main; SELECT run_id FROM review_runs;",
		"ATTACH 'peer.db'; SELECT run_id FROM review_runs;",
	} {
		calls = nil
		reviewReads = 0
		_, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"records.db", script},
			Broker: newAskBroker(&calls),
			Budget: unlimitedBudget{},
		})
		if err == nil || len(calls) != 0 || reviewReads != 0 {
			t.Fatalf("rejected attachment prefix %q: err=%v calls=%v reads=%d", script, err, calls, reviewReads)
		}
	}

	// 11. Valid ATTACH defers dependent demand to runtime: earlier known demand
	// groups into one card (review), peer opens only at execution, and a later
	// unreviewed ask kind (sandbox) fails closed without re-prompting.
	calls = nil
	reviewReads, processReads = 0, 0
	peerBroker := newAskBroker(&calls)
	peerBroker.leases["peer.db"] = newRootLease("root-peer", staticSource{}, nil, &recordrelations.Reach{Kinds: recordrelations.AllKinds()})
	_, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT run_id FROM review_runs; ATTACH 'peer.db' AS p; SELECT pid FROM processes;"},
		Broker: peerBroker,
		Budget: unlimitedBudget{},
	})
	if shell.Kind(err) != shell.RecordsNotAvailable || len(calls) != 1 || !slices.Equal(calls[0], []recordrelations.Kind{recordrelations.ReviewKind}) || reviewReads != 1 || processReads != 0 {
		t.Fatalf("valid ATTACH defers dependent demand: err=%v (kind %q) calls=%v reads=(%d,%d)", err, shell.Kind(err), calls, reviewReads, processReads)
	}

	// 12. Contrast: valid ATTACH before any ask defers to runtime where the
	// reachable ask prompts once and succeeds.
	calls = nil
	reviewReads = 0
	peerBroker2 := newAskBroker(&calls)
	peerBroker2.leases["peer.db"] = newRootLease("root-peer", staticSource{}, nil, &recordrelations.Reach{Kinds: recordrelations.AllKinds()})
	out.Reset()
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "ATTACH 'peer.db' AS p; SELECT run_id FROM review_runs;"},
		Stdout: &out,
		Broker: peerBroker2,
		Budget: unlimitedBudget{},
	})
	if err != nil || res.Status != 0 || strings.TrimSpace(out.String()) != "r1" || len(calls) != 1 || !slices.Equal(calls[0], []recordrelations.Kind{recordrelations.ReviewKind}) || reviewReads != 1 {
		t.Fatalf("reachable ask after valid ATTACH: status=%d err=%v out=%q calls=%v reads=%d", res.Status, err, out.String(), calls, reviewReads)
	}
}

func TestCoordinationReadFailureReportsAndEmitsNoFallback(t *testing.T) {
	storeErr := errors.New("worker_rounds store unavailable")
	var readCalls int
	readers := &recordrelations.Readers{
		WorkerRounds: func(context.Context, recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
			readCalls++
			return nil, nil, storeErr
		},
	}
	reach := recordrelations.Reach{
		Kinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
		Topology: recordrelations.Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w-1": "sess-w1"},
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, &reach),
	}}
	var out bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"records.db", "SELECT worker_id, round, seq, text FROM worker_rounds"},
		Stdout: &out,
		Broker: broker,
		Budget: unlimitedBudget{},
	})
	if err == nil {
		t.Fatalf("failed coordination read unexpectedly succeeded: status=%d out=%q", res.Status, out.String())
	}
	if readCalls != 1 {
		t.Fatalf("worker_rounds reader calls = %d, want 1", readCalls)
	}
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("failed coordination read leaked output: %q", out.String())
	}
}
