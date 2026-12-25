package shell_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// reachCell is one combination of everything a person or a profile can set
// about the records of one kind.
type reachCell struct {
	worker   bool
	kind     string // granted, withheld, denied, ask approved, ask refused
	scoped   bool   // the profile's commands may read records only
	roots    string
	assigned bool
}

func (c reachCell) String() string {
	return fmt.Sprintf("worker=%t kind=%s scoped=%t roots=%q assigned=%t", c.worker, c.kind, c.scoped, c.roots, c.assigned)
}

func (c reachCell) reach(kind recordrelations.Kind) *recordrelations.Reach {
	r := &recordrelations.Reach{Kinds: recordrelations.AllKinds(), CommandExecution: true, LoopbackProbe: true}
	switch c.kind {
	case "withheld":
		delete(r.Kinds, kind)
	case "denied":
		delete(r.Kinds, kind)
		r.DeniedKinds = map[recordrelations.Kind]bool{kind: true}
	case "ask approved", "ask refused":
		r.AskKinds = map[recordrelations.Kind]bool{kind: true}
		r.AdmitAsk = func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
			if c.kind == "ask refused" {
				return recordrelations.ErrAskDenied
			}
			return nil
		}
	}
	if c.scoped {
		r.CommandScope = recordrelations.CommandScopeRecords
		r.RootRelations = []string{"scans"}
	}
	r.Topology = recordrelations.Topology{
		SessionID: "chat", RootSessionID: "chat", VisibleRoots: map[string]bool{},
		ReviewAssignments: map[string]bool{}, ChildWorkerSessions: map[string]string{"w1": "chat-w1"},
	}
	if c.worker {
		r.Topology.SessionID, r.Topology.LegID, r.Topology.WorkerID, r.Topology.IsWorker = "chat-w1", "leg-2", "w1", true
		r.Topology.ChildWorkerSessions = nil
	}
	for _, root := range strings.Fields(c.roots) {
		r.Topology.VisibleRoots[root] = true
	}
	if c.assigned {
		r.Topology.ReviewAssignments["given"] = true
	}
	return r
}

// reachProbe reads one relation of a kind. rows states the kind's rule over the
// fixture, separately from the code that enforces it.
type reachProbe struct {
	kind     recordrelations.Kind
	database string
	sql      string
	// scoped is false for a root's relation that command_scope: records excludes.
	scoped bool
	// all is how many rows the relation's own reader returns.
	all  int
	rows func(reachCell) []string
}

func visibleRootRows(c reachCell) []string { return strings.Fields(c.roots) }

var reachProbes = []reachProbe{
	{recordrelations.SessionKind, "records.db", "SELECT handle_id FROM observations", true, 6, func(c reachCell) []string {
		if c.worker {
			return []string{"w1 now"}
		}
		return []string{"chat", "w1 before", "w1 now"}
	}},
	{recordrelations.CoordinationKind, "records.db", "SELECT text FROM worker_rounds", true, 2, func(reachCell) []string {
		return []string{"w1"}
	}},
	{recordrelations.ReviewKind, "records.db", "SELECT assignment_id FROM review_subjects", true, 2, func(c reachCell) []string {
		switch {
		case !c.worker:
			return []string{"given", "other"}
		case c.assigned:
			return []string{"given"}
		}
		return nil
	}},
	{recordrelations.SandboxKind, "records.db", "SELECT name FROM processes", true, 1, func(reachCell) []string {
		return []string{"server"}
	}},
	{recordrelations.RootKind, "app.db", "SELECT path FROM source_changes", false, 2, visibleRootRows},
	{recordrelations.RootKind, "app.db", "SELECT scan_id FROM scan_runs", true, 2, visibleRootRows},
}

// everyonesRows answers with every row, as a reader that forgot to limit itself would.
func everyonesRows() *recordrelations.Readers {
	observation := func(handle, session string, worker, leg *string) recordrelations.ObservationsRow {
		return recordrelations.ObservationsRow{
			HandleId: handle, SessionId: session, WorkerId: worker, LegId: leg,
			Tool: "read", Kind: "file", Status: "ok", Resolution: "ok", CreatedAt: "2026-12-20T00:00:00Z",
		}
	}
	return &recordrelations.Readers{
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ObservationsRow{
				observation("chat", "chat", nil, nil),
				observation("w1 before", "chat-w1", strPtr("w1"), strPtr("leg-1")),
				observation("w1 now", "chat-w1", strPtr("w1"), strPtr("leg-2")),
				observation("stranger", "elsewhere", nil, nil),
				observation("stranger's worker", "elsewhere-w2", strPtr("w2"), strPtr("leg-3")),
				observation("mismatched", "elsewhere", strPtr("w1"), strPtr("leg-2")),
			}, nil, nil
		},
		WorkerRounds: func(context.Context, recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.WorkerRoundsRow{
				{WorkerId: "w1", Round: 1, Seq: 1, FromActor: "coordinator", Text: strPtr("w1")},
				{WorkerId: "w2", Round: 1, Seq: 1, FromActor: "coordinator", Text: strPtr("w2")},
			}, nil, nil
		},
		ReviewSubjects: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewSubjectsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ReviewSubjectsRow{{AssignmentId: "given", Subject: "{}"}, {AssignmentId: "other", Subject: "{}"}}, nil, nil
		},
		Processes: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ProcessesRow{{Pid: 7, Name: "server", State: "running"}}, nil, nil
		},
		SourceChanges: func(context.Context, recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.SourceChangesRow{
				{Seq: 1, Epoch: "e", RootId: strPtr("app"), Path: "app", Actor: "you"},
				{Seq: 2, Epoch: "e", RootId: strPtr("lib"), Path: "lib", Actor: "you"},
			}, nil, nil
		},
		ScanRuns: func(context.Context, recordrelations.Request) ([]recordrelations.ScanRunsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanRunsRow{
				{ScanId: "app", Scanner: "opengrep", RootId: strPtr("app"), State: "completed"},
				{ScanId: "lib", Scanner: "opengrep", RootId: strPtr("lib"), State: "completed"},
			}, nil, nil
		},
	}
}

// reachRoutes are the two ways an agent's statement reaches the records: one
// sqlite3 program, and a connection a Python program holds. Each answers with
// the rows and whether the answer says that rows are withheld.
var reachRoutes = map[string]func(*testing.T, *reachBrokerStub, reachProbe) ([]string, bool, error){
	"sqlite3": func(t *testing.T, broker *reachBrokerStub, probe reachProbe) ([]string, bool, error) {
		var out bytes.Buffer
		res, err := shell.Run(t.Context(), shell.Invocation{Args: []string{probe.database, probe.sql}, Stdout: &out, Broker: broker, Budget: unlimitedBudget{}})
		return strings.FieldsFunc(out.String(), func(r rune) bool { return r == '\n' }), withheldIn(res.Coverage) && res.Status == 3, err
	},
	"python": func(t *testing.T, broker *reachBrokerStub, probe reachProbe) ([]string, bool, error) {
		conn, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{probe.database}, Broker: broker, Budget: unlimitedBudget{}})
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = conn.Close() }()
		cursor, err := conn.Execute(probe.sql, shell.Parameters{})
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = cursor.Close() }()
		var rows []string
		for {
			row, err := cursor.Next()
			if err != nil || row == nil {
				return rows, withheldIn(cursor.Coverage()) && cursor.Status() == 3, err
			}
			rows = append(rows, fmt.Sprint(row[0]))
		}
	},
}

// withheldIn reports whether coverage says that rows of a relation are withheld,
// and nothing about them, not even how many.
func withheldIn(coverage []recordrelations.CoverageEntry) bool {
	return slices.ContainsFunc(coverage, func(entry recordrelations.CoverageEntry) bool {
		return entry == recordrelations.CoverageEntry{Relation: entry.Relation, Reason: recordrelations.ReasonWithheld, Subject: string(entry.Relation), Count: 1}
	})
}

func reachCells() []reachCell {
	var cells []reachCell
	for _, worker := range []bool{false, true} {
		for _, kind := range []string{"granted", "withheld", "denied", "ask approved", "ask refused"} {
			for _, scoped := range []bool{false, true} {
				for _, roots := range []string{"", "app", "app lib"} {
					for _, assigned := range []bool{false, true} {
						cells = append(cells, reachCell{worker, kind, scoped, roots, assigned})
					}
				}
			}
		}
	}
	return cells
}

// Every reader gets exactly the rows its kind's rule gives it, on both routes
// and in both databases, whatever the relation's own reader returns, and learns
// when there were more.
func TestRecordsReachSweep(t *testing.T) {
	readers := everyonesRows()
	for _, cell := range reachCells() {
		for _, probe := range reachProbes {
			for _, route := range slices.Sorted(maps.Keys(reachRoutes)) {
				reach := cell.reach(probe.kind)
				broker := &reachBrokerStub{leases: map[string]*shell.Lease{
					"records.db": newRecordsLease("records", readers, reach),
					"app.db":     newRootLease("app", staticSource{}, readers, reach),
				}}
				rows, withheld, err := reachRoutes[route](t, broker, probe)
				if cell.kind == "withheld" || cell.kind == "denied" || cell.kind == "ask refused" || cell.scoped && !probe.scoped {
					if shell.Kind(err) != shell.RecordsNotAvailable || len(rows) != 0 {
						t.Errorf("%s, %s: %q gave %q and %v, want a refusal", route, cell, probe.sql, rows, err)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s, %s: %q: %v", route, cell, probe.sql, err)
					continue
				}
				slices.Sort(rows)
				if want := probe.rows(cell); !slices.Equal(rows, want) {
					t.Errorf("%s, %s: %q gave %q, want %q", route, cell, probe.sql, rows, want)
				} else if withheld != (len(want) < probe.all) {
					t.Errorf("%s, %s: %q gave %d of %d rows, reported as withheld %t", route, cell, probe.sql, len(want), probe.all, withheld)
				}
			}
		}
	}
}

// The tables a reader can list are the ones it may read, and the database's own
// bookkeeping is never among them.
func TestRecordsReachListsOnlyReadableTables(t *testing.T) {
	kindOf := map[recordrelations.Database]string{recordrelations.RecordsDatabase: "records.db", recordrelations.RootDatabase: "app.db"}
	for _, withheld := range slices.Sorted(maps.Keys(recordrelations.AllKinds())) {
		reach := reachCell{kind: "withheld", roots: "app"}.reach(withheld)
		broker := &reachBrokerStub{leases: map[string]*shell.Lease{
			"records.db": newRecordsLease("records", &recordrelations.Readers{}, reach),
			"app.db":     newRootLease("app", staticSource{}, &recordrelations.Readers{}, reach),
		}}
		listed := map[string][]string{}
		for _, database := range kindOf {
			names, _, err := reachRoutes["sqlite3"](t, broker, reachProbe{database: database, sql: "SELECT name FROM sqlite_schema WHERE type = 'table'"})
			if err != nil {
				t.Fatalf("list %s without %s: %v", database, withheld, err)
			}
			listed[database] = names
			for _, internal := range []string{"howl_owner", "howl_checkpoint", "howl_outbox", "howl_commits", "howl_objects"} {
				if slices.Contains(names, internal) {
					t.Errorf("%s lists %s", database, internal)
				}
				if _, _, err := reachRoutes["sqlite3"](t, broker, reachProbe{database: database, sql: "SELECT * FROM " + internal}); err == nil {
					t.Errorf("%s reads %s", database, internal)
				}
			}
		}
		for _, rel := range recordrelations.All() {
			// The probe capability admits endpoint_readiness without its kind.
			want := rel.Kind != withheld || rel.ExecutionCapability == recordrelations.ExecutionLoopbackProbe
			if got := slices.Contains(listed[kindOf[rel.Database]], string(rel.Name)); got != want {
				t.Errorf("without %s, %s listed=%t, want %t", withheld, rel.Name, got, want)
			}
		}
	}
}
