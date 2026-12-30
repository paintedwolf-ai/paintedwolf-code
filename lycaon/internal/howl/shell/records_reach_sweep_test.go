package shell_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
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
	rel      recordrelations.Name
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
	{recordrelations.Observations, recordrelations.SessionKind, "records.db", "SELECT handle_id FROM observations", true, 6, func(c reachCell) []string {
		if c.worker {
			return []string{"w1 now"}
		}
		return []string{"chat", "w1 before", "w1 now"}
	}},
	{recordrelations.WorkerRounds, recordrelations.CoordinationKind, "records.db", "SELECT text FROM worker_rounds", true, 2, func(reachCell) []string {
		return []string{"w1"}
	}},
	{recordrelations.ReviewSubjects, recordrelations.ReviewKind, "records.db", "SELECT assignment_id FROM review_subjects", true, 2, func(c reachCell) []string {
		switch {
		case !c.worker:
			return []string{"given", "other"}
		case c.assigned:
			return []string{"given"}
		}
		return nil
	}},
	{recordrelations.Processes, recordrelations.SandboxKind, "records.db", "SELECT name FROM processes", true, 1, func(reachCell) []string {
		return []string{"server"}
	}},
	{recordrelations.SourceChanges, recordrelations.RootKind, "app.db", "SELECT path FROM source_changes", false, 2, visibleRootRows},
	{recordrelations.ScanRuns, recordrelations.RootKind, "app.db", "SELECT scan_id FROM scan_runs", true, 2, visibleRootRows},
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
			one := int64(1)
			return []recordrelations.WorkerRoundsRow{
				{WorkerId: "w1", Round: &one, Seq: &one, FromActor: strPtr("coordinator"), Text: strPtr("w1")},
				{WorkerId: "w2", Round: &one, Seq: &one, FromActor: strPtr("coordinator"), Text: strPtr("w2")},
			}, nil, nil
		},
		ReviewSubjects: func(context.Context, recordrelations.Request) ([]recordrelations.ReviewSubjectsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ReviewSubjectsRow{{AssignmentId: "given", Subject: "{}"}, {AssignmentId: "other", Subject: "{}"}}, nil, nil
		},
		Processes: func(context.Context, recordrelations.Request) ([]recordrelations.ProcessesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ProcessesRow{{Pid: 7, Name: "server", State: strPtr("running")}}, nil, nil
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
				if cell.kind == "withheld" || cell.kind == "denied" || cell.kind == "ask refused" || cell.scoped && !probe.scoped || (cell.worker && !cell.assigned && probe.rel == recordrelations.ReviewSubjects) {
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
				wantWithheld := len(probe.rows(cell)) < probe.all && !(cell.worker && recordrelations.IsWorkerNarrowed(probe.rel))
				if want := probe.rows(cell); !slices.Equal(rows, want) {
					t.Errorf("%s, %s: %q gave %q, want %q", route, cell, probe.sql, rows, want)
				} else if withheld != wantWithheld {
					t.Errorf("%s, %s: %q gave %d of %d rows, reported as withheld %t, want %t", route, cell, probe.sql, len(want), probe.all, withheld, wantWithheld)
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

type twoWorkerRosterStub struct {
	board   []api.BoardWorker
	records []workerrecords.Worker
	rounds  map[string][]workerrecords.Round
	msgs    map[string][]workerrecords.Message
	tasks   []api.WorkerTask
}

func (s twoWorkerRosterStub) BoardWorkers(context.Context, string) ([]api.BoardWorker, error) {
	return s.board, nil
}
func (s twoWorkerRosterStub) WorkerRecords(context.Context, string) ([]workerrecords.Worker, error) {
	return s.records, nil
}
func (s twoWorkerRosterStub) WorkerRounds(_ context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, error) {
	return s.rounds[workerID], s.msgs[workerID], nil
}
func (s twoWorkerRosterStub) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return s.tasks, nil
}
func (s twoWorkerRosterStub) Reservations(context.Context, string) ([]api.BoardReservationEntry, error) {
	return nil, nil
}
func (s twoWorkerRosterStub) WorkerTouchedPaths(context.Context, string) ([]layeredfs.QualifiedPath, bool, error) {
	return nil, true, nil
}

type twoWorkerOverlayStub struct {
	entries []coordinationrecords.OverlayPathEntry
}

func (s twoWorkerOverlayStub) OverlayPaths(context.Context, string, string, string) ([]coordinationrecords.OverlayPathEntry, []recordrelations.Incomplete, error) {
	return s.entries, nil, nil
}

type twoWorkerReviewStub struct {
	subjects []coordinationrecords.ReviewSubjectRecord
}

func (s twoWorkerReviewStub) Runs(context.Context, string) ([]coordinationrecords.ReviewRunRecord, error) {
	return nil, nil
}
func (s twoWorkerReviewStub) Assignments(context.Context, string) ([]coordinationrecords.ReviewAssignmentRecord, error) {
	return nil, nil
}
func (s twoWorkerReviewStub) Subjects(context.Context, string) ([]coordinationrecords.ReviewSubjectRecord, error) {
	return s.subjects, nil
}

// TestWorkerNarrowedExactIDReportsWithheld sweeps every relation that narrows
// to the asking worker: non-id, own-id, and nonexistent-id queries stay status 0
// without a withheld gap, while an exact-id lookup for another worker's record
// returns no rows, status 3, and a single anonymized withheld gap on both routes.
func TestWorkerNarrowedExactIDReportsWithheld(t *testing.T) {
	roster := twoWorkerRosterStub{
		board: []api.BoardWorker{
			{WorkerID: "w1", Name: "alpha", State: api.WorkerStateWorking, LatestJobID: "task-w1", ChildSessionID: "chat-w1", UpdatedAt: "2026-12-20T00:00:00Z"},
			{WorkerID: "w2", Name: "beta", State: api.WorkerStateWorking, LatestJobID: "task-w2", ChildSessionID: "chat-w2", UpdatedAt: "2026-12-20T00:00:01Z"},
		},
		records: []workerrecords.Worker{
			{ID: "w1", SessionID: "chat", Name: "alpha", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "chat-w1", CreatedAt: "2026-12-20T00:00:00Z"},
			{ID: "w2", SessionID: "chat", Name: "beta", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "chat-w2", CreatedAt: "2026-12-20T00:00:01Z"},
		},
		rounds: map[string][]workerrecords.Round{
			"w1": {{WorkerID: "w1", Ordinal: 1, JobID: "task-w1", ResultID: "ov-w1", CreatedAt: "2026-12-20T00:00:00Z"}},
			"w2": {{WorkerID: "w2", Ordinal: 1, JobID: "task-w2", ResultID: "ov-w2", CreatedAt: "2026-12-20T00:00:01Z"}},
		},
		msgs: map[string][]workerrecords.Message{
			"w1": {{WorkerID: "w1", RoundOrdinal: 1, Seq: 1, SenderRole: workerrecords.RoleCoordinator, Body: "w1-msg", CreatedAt: "2026-12-20T00:00:00Z"}},
			"w2": {{WorkerID: "w2", RoundOrdinal: 1, Seq: 1, SenderRole: workerrecords.RoleCoordinator, Body: "w2-msg", CreatedAt: "2026-12-20T00:00:01Z"}},
		},
		tasks: []api.WorkerTask{
			{ID: "task-w1", WorkerRecordID: "w1", Files: []string{"a.go"}, Result: &api.WorkerResult{HintCode: "ok"}},
			{ID: "task-w2", WorkerRecordID: "w2", Files: []string{"b.go"}, Result: &api.WorkerResult{HintCode: "ok"}},
		},
	}
	overlays := twoWorkerOverlayStub{entries: []coordinationrecords.OverlayPathEntry{
		{OverlayID: "ov-w1", WorkerID: "w1", RootID: "app", Path: "a.go", ChangeKind: "modified", Complete: true},
		{OverlayID: "ov-w2", WorkerID: "w2", RootID: "app", Path: "b.go", ChangeKind: "modified", Complete: true},
	}}
	reviews := twoWorkerReviewStub{subjects: []coordinationrecords.ReviewSubjectRecord{
		{AssignmentID: "assign-w1", RunID: "run-1", JobID: "task-w1", Purpose: "review", Candidate: coordinationrecords.ReviewSubjectCandidate{Summary: "own"}},
		{AssignmentID: "assign-w2", RunID: "run-1", JobID: "task-w2", Purpose: "review", Candidate: coordinationrecords.ReviewSubjectCandidate{Summary: "peer"}},
	}}

	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:         "chat-w1",
		RootSessionID:     "chat",
		IsWorker:          true,
		WorkerID:          "w1",
		WorkerJobID:       "task-w1",
		ActiveRunID:       "run-1",
		VisibleRoots:      map[string]bool{"app": true},
		ReviewAssignments: map[string]bool{"assign-w1": true},
		Workers:           roster,
		Overlays:          overlays,
		Reviews:           reviews,
	})
	reach := &recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:         "chat-w1",
			RootSessionID:     "chat",
			WorkerID:          "w1",
			IsWorker:          true,
			VisibleRoots:      map[string]bool{"app": true},
			ReviewAssignments: map[string]bool{"assign-w1": true},
		},
	}
	broker := &reachBrokerStub{leases: map[string]*shell.Lease{
		"records.db": newRecordsLease("records", readers, reach),
	}}

	type idCase struct {
		col   string
		own   string
		other string
	}
	cases := map[recordrelations.Name]struct {
		selectCol string
		wantOwn   string
		ids       []idCase
	}{
		recordrelations.Workers: {
			selectCol: "worker_id", wantOwn: "w1",
			ids: []idCase{
				{col: "worker_id", own: "w1", other: "w2"},
				{col: "latest_task_id", own: "task-w1", other: "task-w2"},
				{col: "child_session_id", own: "chat-w1", other: "chat-w2"},
			},
		},
		recordrelations.WorkerRounds: {
			selectCol: "worker_id", wantOwn: "w1",
			ids: []idCase{
				{col: "worker_id", own: "w1", other: "w2"},
				{col: "overlay_id", own: "ov-w1", other: "ov-w2"},
				{col: "result_handle", own: "ov-w1", other: "ov-w2"},
			},
		},
		recordrelations.WorkerReports: {
			selectCol: "task_id", wantOwn: "task-w1",
			ids: []idCase{{col: "task_id", own: "task-w1", other: "task-w2"}},
		},
		recordrelations.WorkerPaths: {
			selectCol: "task_id", wantOwn: "task-w1",
			ids: []idCase{{col: "task_id", own: "task-w1", other: "task-w2"}},
		},
		recordrelations.OverlayPaths: {
			selectCol: "overlay_id", wantOwn: "ov-w1",
			ids: []idCase{
				{col: "overlay_id", own: "ov-w1", other: "ov-w2"},
				{col: "worker_id", own: "w1", other: "w2"},
			},
		},
		recordrelations.ReviewSubjects: {
			selectCol: "assignment_id", wantOwn: "assign-w1",
			ids: []idCase{{col: "assignment_id", own: "assign-w1", other: "assign-w2"}},
		},
	}

	// Ensure the sweep covers every worker-narrowed relation and every declared exact-id column.
	for _, rel := range recordrelations.WorkerNarrowedRelations() {
		spec, ok := cases[rel]
		if !ok {
			t.Fatalf("missing sweep case for worker-narrowed relation %s", rel)
		}
		var testedCols []string
		for _, idc := range spec.ids {
			testedCols = append(testedCols, idc.col)
		}
		wantCols := recordrelations.WorkerNarrowedIDColumns(rel)
		if !slices.Equal(testedCols, wantCols) {
			t.Fatalf("%s sweep columns = %v, want %v", rel, testedCols, wantCols)
		}
		for _, route := range slices.Sorted(maps.Keys(reachRoutes)) {
			// 1. Query without an exact id returns own rows only, status 0, no withheld gap.
			allSQL := fmt.Sprintf("SELECT %s FROM %s", spec.selectCol, rel)
			rows, withheld, err := reachRoutes[route](t, broker, reachProbe{database: "records.db", sql: allSQL})
			if err != nil || withheld || !slices.Equal(rows, []string{spec.wantOwn}) {
				t.Errorf("%s %s unfiltered: rows=%q withheld=%t err=%v, want [%s] withheld=false", route, rel, rows, withheld, err, spec.wantOwn)
			}
			for _, idc := range spec.ids {
				// 2. Own exact id returns own rows, status 0, no withheld gap.
				ownSQL := fmt.Sprintf("SELECT %s FROM %s WHERE %s = '%s'", spec.selectCol, rel, idc.col, idc.own)
				rows, withheld, err := reachRoutes[route](t, broker, reachProbe{database: "records.db", sql: ownSQL})
				if err != nil || withheld || !slices.Equal(rows, []string{spec.wantOwn}) {
					t.Errorf("%s %s own %s: rows=%q withheld=%t err=%v, want [%s] withheld=false", route, rel, idc.col, rows, withheld, err, spec.wantOwn)
				}
				// 3. Another worker's exact id returns 0 rows, status 3, and anonymized withheld gap (count 1).
				otherSQL := fmt.Sprintf("SELECT %s FROM %s WHERE %s = '%s'", spec.selectCol, rel, idc.col, idc.other)
				rows, withheld, err = reachRoutes[route](t, broker, reachProbe{database: "records.db", sql: otherSQL})
				if err != nil || !withheld || len(rows) != 0 {
					t.Errorf("%s %s other %s: rows=%q withheld=%t err=%v, want [] withheld=true", route, rel, idc.col, rows, withheld, err)
				}
				// 4. Nonexistent id returns 0 rows, status 0, no withheld gap.
				missingSQL := fmt.Sprintf("SELECT %s FROM %s WHERE %s = 'no-such-id'", spec.selectCol, rel, idc.col)
				rows, withheld, err = reachRoutes[route](t, broker, reachProbe{database: "records.db", sql: missingSQL})
				if err != nil || withheld || len(rows) != 0 {
					t.Errorf("%s %s missing %s: rows=%q withheld=%t err=%v, want [] withheld=false", route, rel, idc.col, rows, withheld, err)
				}
			}
		}
	}
}
