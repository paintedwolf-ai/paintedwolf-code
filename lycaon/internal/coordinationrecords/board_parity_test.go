package coordinationrecords

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerSource struct {
	stops        map[string]*workerrecords.JobStop
	workers      []api.BoardWorker
	tasks        []api.WorkerTask
	records      []workerrecords.Worker
	rounds       map[string][]workerrecords.Round
	messages     map[string][]workerrecords.Message
	touches      *workerworkspace.TouchLedger
	states       map[string]map[int64]workerrecords.MessageState
	reservations []api.BoardReservationEntry
}

func (s *stubWorkerSource) BoardWorkers(_ context.Context, _ string) ([]api.BoardWorker, error) {
	return s.workers, nil
}
func (s *stubWorkerSource) WorkerTasks(_ context.Context, _ string) ([]api.WorkerTask, error) {
	return s.tasks, nil
}
func (s *stubWorkerSource) JobStop(ctx context.Context, jobID string) (*workerrecords.JobStop, error) {
	return s.stops[jobID], nil
}

func (s *stubWorkerSource) WorkerRecords(_ context.Context, _ string) ([]workerrecords.Worker, error) {
	return s.records, nil
}
func (s *stubWorkerSource) WorkerRounds(_ context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, error) {
	return s.rounds[workerID], s.messages[workerID], nil
}
func (s *stubWorkerSource) WorkerTouchedPaths(_ context.Context, jobID string) ([]layeredfs.QualifiedPath, bool, error) {
	if s.touches == nil {
		return nil, true, nil
	}
	paths, complete := s.touches.Lookup(jobID)
	return paths, complete, nil
}
func (s *stubWorkerSource) MessageStates(_ context.Context, workerID string) (map[int64]workerrecords.MessageState, error) {
	return s.states[workerID], nil
}
func (s *stubWorkerSource) Reservations(_ context.Context, _ string) ([]api.BoardReservationEntry, error) {
	return s.reservations, nil
}

// recordsBroker opens records.db over the given readers and nothing else.
type recordsBroker struct{ readers *recordrelations.Readers }

func (b recordsBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	if operand != "records.db" {
		return nil, fmt.Errorf("unexpected database %q", operand)
	}
	return &shell.Lease{
		RootID:        "records",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: b.readers,
		Validate:      func(context.Context) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (recordsBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

func (recordsBroker) Publish(_ context.Context, _ []string, fn func() error) error { return fn() }

type noBudget struct{}

func (noBudget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

// Independent roster priority order (matching workerroster.Source.rows:
// attention priority ASC, updated_at DESC, name ASC). Computed directly from
// raw BoardWorker fixtures rather than readers.Workers output.
var rosterStatePriority = map[api.WorkerState]int{
	api.WorkerStateAsking:     0,
	api.WorkerStateRecovering: 1,
	api.WorkerStateFailed:     2,
	api.WorkerStateDelivered:  3,
	api.WorkerStateClosed:     4,
	api.WorkerStateWorking:    5,
	api.WorkerStateWaiting:    6,
	api.WorkerStatePlanned:    7,
	api.WorkerStateIdle:       8,
}

func refSortWorkersAttention(workers []api.BoardWorker) []api.BoardWorker {
	out := slices.Clone(workers)
	sort.Slice(out, func(i, j int) bool {
		pi, oki := rosterStatePriority[out[i].State]
		pj, okj := rosterStatePriority[out[j].State]
		if oki != okj {
			return oki
		}
		if oki && pi != pj {
			return pi < pj
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func build45WorkerFixture() *stubWorkerSource {
	states := []api.WorkerState{
		api.WorkerStateAsking,
		api.WorkerStateRecovering,
		api.WorkerStateFailed,
		api.WorkerStateDelivered,
		api.WorkerStateWorking,
		api.WorkerStateWaiting,
		api.WorkerStatePlanned,
		api.WorkerStateIdle,
		api.WorkerStateClosed,
	}
	src := &stubWorkerSource{
		rounds:   map[string][]workerrecords.Round{},
		messages: map[string][]workerrecords.Message{},
	}
	for i := 1; i <= 45; i++ {
		wid := fmt.Sprintf("w-%02d", i)
		jobID := fmt.Sprintf("job-%02d", i)
		st := states[(i-1)%len(states)]
		reason := api.WorkerStateReason("")
		if st == api.WorkerStateAsking {
			reason = api.WorkerStateReason("approval_wait")
		}
		bp := ""
		if i%3 == 0 {
			bp = "blueprints/auth.md"
		}
		updated := fmt.Sprintf("2026-12-22T00:%02d:00Z", i%60)
		src.workers = append(src.workers, api.BoardWorker{
			WorkerID:           wid,
			Name:               fmt.Sprintf("worker-%02d", i),
			AgentType:          "implement",
			ChildSessionID:     fmt.Sprintf("child-%02d", i),
			LatestJobID:        jobID,
			WorkspaceState:     "retained",
			State:              st,
			Reason:             reason,
			About:              fmt.Sprintf("task %d", i),
			UnreadMessageCount: i % 4,
			UpdatedAt:          updated,
			ReadPaths:          []string{fmt.Sprintf("src/f%02d.go", i)},
		})
		src.records = append(src.records, workerrecords.Worker{
			ID:            wid,
			Name:          fmt.Sprintf("worker-%02d", i),
			AgentType:     "implement",
			ScopeMode:     "write",
			BlueprintPath: bp,
			CreatedAt:     "2026-12-22T00:00:00Z",
		})
		src.tasks = append(src.tasks, api.WorkerTask{
			ID:              jobID,
			WorkerRecordID:  wid,
			WorkerName:      fmt.Sprintf("worker-%02d", i),
			AgentType:       "implement",
			WorkspaceRootID: "root-a",
			ResultHandle:    fmt.Sprintf("ov-%02d", i),
			TouchedPaths:    []string{fmt.Sprintf("src/f%02d.go", i)},
			Result: &api.WorkerResult{
				Status: "complete",
				CompletionReport: &api.WorkerCompletionReport{
					LegStatus:     "complete",
					FilesModified: []string{fmt.Sprintf("src/f%02d.go", i)},
				},
				ChangeReport: &api.WorkerChangeReport{
					ChangedPaths: []string{fmt.Sprintf("src/f%02d.go", i)},
					DiffStat:     []api.WorkerDiffStat{{Path: fmt.Sprintf("src/f%02d.go", i), Insertions: i, Deletions: 1}},
				},
			},
		})
	}
	return src
}

// TestPackBoardFieldTableParity verifies stable worker IDs are never
// substituted with display names and unknown round messages fail closed.
func TestPackBoardFieldTableParity(t *testing.T) {
	src := build45WorkerFixture()
	// Add a worker with empty WorkerID and no matching record: must NOT fall back to display Name.
	src.workers = append(src.workers, api.BoardWorker{Name: "display-only-no-id", State: api.WorkerStateIdle})

	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})

	rows, gaps, err := readers.Workers(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read workers: %v", err)
	}
	if len(rows) != 45 {
		t.Fatalf("got %d workers, want 45 (unnamed-id worker must be skipped, not keyed by display name)", len(rows))
	}
	if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonUnreadable {
		t.Fatalf("unnamed-id worker gaps = %+v, want 1 unreadable gap", gaps)
	}
	if rows[0].State != "asking" || rows[0].Reason == nil || *rows[0].Reason != "approval_wait" {
		t.Fatalf("asking worker missing reason: got state=%q reason=%v", rows[0].State, rows[0].Reason)
	}

	// A reply names every message it answers as a JSON array.
	src.rounds["w-01"] = []workerrecords.Round{{Ordinal: 1}}
	src.messages["w-01"] = []workerrecords.Message{
		{Seq: 4, RoundOrdinal: 1, SenderRole: workerrecords.RoleCoordinator, Body: "q", CreatedAt: "2026-12-22T00:00:00Z"},
		{Seq: 5, RoundOrdinal: 1, SenderRole: workerrecords.RoleWorker, Body: "a", ReplyTo: []int64{3, 4}, CreatedAt: "2026-12-22T00:01:00Z"},
	}
	roundRows, _, err := readers.WorkerRounds(t.Context(), recordrelations.Request{Equal: map[string]any{"worker_id": "w-01"}})
	if err != nil || len(roundRows) != 2 {
		t.Fatalf("read worker_rounds: len=%d err=%v", len(roundRows), err)
	}
	if roundRows[0].ReplyTo != nil {
		t.Fatalf("non-reply message reply_to = %v, want nil", *roundRows[0].ReplyTo)
	}
	if roundRows[1].ReplyTo == nil || *roundRows[1].ReplyTo != "[3,4]" {
		t.Fatalf("reply_to = %v, want \"[3,4]\"", roundRows[1].ReplyTo)
	}
}

// The declaration that an agent reads shows how to find the answers to a message, and that condition finds
// each answer once, whichever of its messages is asked for.
func TestAnswersAreFoundAsTheDeclarationShows(t *testing.T) {
	src := build45WorkerFixture()
	src.rounds["w-01"] = []workerrecords.Round{{Ordinal: 1}}
	src.messages["w-01"] = []workerrecords.Message{
		{Seq: 4, RoundOrdinal: 1, SenderRole: workerrecords.RoleCoordinator, Body: "q", CreatedAt: "2026-12-22T00:00:00Z"},
		{Seq: 5, RoundOrdinal: 1, SenderRole: workerrecords.RoleWorker, Body: "both", ReplyTo: []int64{3, 4}, CreatedAt: "2026-12-22T00:01:00Z"},
		{Seq: 6, RoundOrdinal: 1, SenderRole: workerrecords.RoleWorker, Body: "other", ReplyTo: []int64{40}, CreatedAt: "2026-12-22T00:02:00Z"},
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})
	conn, err := shell.OpenReader(t.Context(), shell.Invocation{Args: []string{"records.db"}, Broker: recordsBroker{readers}, Budget: noBudget{}})
	testutil.FailErr(t, "open records reader", err)
	defer func() { _ = conn.Close() }()

	objects, err := schema.Records()
	testutil.FailErr(t, "read the declarations", err)
	i := slices.IndexFunc(objects, func(o schema.Object) bool { return o.Qualified() == "records.worker_rounds" })
	if i < 0 {
		t.Fatal("worker_rounds has no declaration")
	}
	// Run the example in reply_to's column comment, independent of the prose around it.
	example := regexp.MustCompile(`(?is)\breply_to\s+TEXT\s*/\*[^*]*?\b(EXISTS\s*\([^*]*\))`).FindStringSubmatch(objects[i].SQL)
	if example == nil {
		t.Fatal("reply_to has no example condition")
	}
	sequence := regexp.MustCompile(`\b4\b`)
	for asked, want := range map[string][]int64{"4": {5}, "3": {5}, "40": {6}, "5": nil} {
		cur, err := conn.Execute("SELECT seq FROM worker_rounds WHERE "+sequence.ReplaceAllString(example[1], asked)+" ORDER BY seq", shell.Parameters{})
		testutil.FailErr(t, "ask for the answers to "+asked, err)
		var got []int64
		for {
			row, err := cur.Next()
			testutil.FailErr(t, "read the answers to "+asked, err)
			if row == nil {
				break
			}
			got = append(got, row[0].(int64))
		}
		testutil.FailErr(t, "close", cur.Close())
		if !slices.Equal(got, want) {
			t.Errorf("answers to %s = %v, want %v", asked, got, want)
		}
	}
	src.messages["w-01"][0].RoundOrdinal = 2
	if _, _, err := readers.WorkerRounds(t.Context(), recordrelations.Request{Equal: map[string]any{"worker_id": "w-01"}}); err == nil {
		t.Fatal("an unknown round was silently dropped")
	}
}

// TestEachWorkerOnceSQLKeysetAndAttentionOrder pages and orders workers in SQL
// and compares the result with the model above.
func TestEachWorkerOnceSQLKeysetAndAttentionOrder(t *testing.T) {
	src := build45WorkerFixture()
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})

	broker := recordsBroker{readers}
	conn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Broker: broker,
		Budget: noBudget{},
	})
	if err != nil {
		t.Fatalf("open records reader: %v", err)
	}
	defer func() { _ = conn.Close() }()

	queryIDs := func(sqlText string, params shell.Parameters) []string {
		t.Helper()
		cur, err := conn.Execute(sqlText, params)
		if err != nil {
			t.Fatalf("execute %q: %v", sqlText, err)
		}
		defer func() { _ = cur.Close() }()
		var ids []string
		for {
			row, err := cur.Next()
			if err != nil {
				t.Fatalf("next: %v", err)
			}
			if row == nil {
				break
			}
			ids = append(ids, row[0].(string))
		}
		return ids
	}

	// 1. Actual SQL keyset paging across 3 pages while 2 workers mutate state mid-pass.
	p1 := queryIDs("SELECT worker_id FROM workers ORDER BY worker_id LIMIT 20", shell.Parameters{})
	if len(p1) != 20 {
		t.Fatalf("SQL page 1 len=%d, want 20", len(p1))
	}
	src.workers[4].State = api.WorkerStateAsking
	src.workers[25].State = api.WorkerStateClosed

	p2 := queryIDs("SELECT worker_id FROM workers WHERE worker_id > ? ORDER BY worker_id LIMIT 20", shell.Parameters{Positional: []any{p1[len(p1)-1]}})
	p3 := queryIDs("SELECT worker_id FROM workers WHERE worker_id > ? ORDER BY worker_id LIMIT 20", shell.Parameters{Positional: []any{p2[len(p2)-1]}})

	seen := map[string]int{}
	for _, page := range [][]string{p1, p2, p3} {
		for _, id := range page {
			seen[id]++
		}
	}
	if len(seen) != 45 {
		t.Fatalf("SQL keyset pass saw %d unique workers, want 45", len(seen))
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("worker %s seen %d times in SQL keyset pass, want 1", id, count)
		}
	}

	// 2. Actual SQL attention query matches the independent roster order
	// (including equal UpdatedAt tie-breaking by Name ASC, and listed closed
	// workers ranking before working ones).
	src.workers[0].UpdatedAt = "2026-12-22T00:59:00Z"
	src.workers[9].UpdatedAt = "2026-12-22T00:59:00Z"
	src.workers[0].Name = "worker-zeta"
	src.workers[9].Name = "worker-alpha"
	sqlAttention := queryIDs(
		"SELECT worker_id FROM workers ORDER BY attention_rank, updated_at DESC, name LIMIT 30",
		shell.Parameters{},
	)
	refOrdered := refSortWorkersAttention(src.workers)[:30]
	for i, want := range refOrdered {
		if sqlAttention[i] != want.WorkerID {
			t.Fatalf("SQL attention[%d]=%q, independent roster=%q", i, sqlAttention[i], want.WorkerID)
		}
	}
	if sqlAttention[0] != src.workers[9].WorkerID || sqlAttention[1] != src.workers[0].WorkerID {
		t.Fatalf("equal-timestamp tie-break got [%q, %q], want [%q (%s), %q (%s)]",
			sqlAttention[0], sqlAttention[1],
			src.workers[9].WorkerID, src.workers[9].Name,
			src.workers[0].WorkerID, src.workers[0].Name)
	}
	// Listed closed workers must rank ahead of working workers (matching workerroster.priority).
	rawRows, _, err := readers.Workers(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read workers for rank check: %v", err)
	}
	var closedRank, workingRank *int64
	for _, r := range rawRows {
		if r.State == api.WorkerStateClosed && closedRank == nil {
			closedRank = r.AttentionRank
		}
		if r.State == api.WorkerStateWorking && workingRank == nil {
			workingRank = r.AttentionRank
		}
	}
	if closedRank == nil || workingRank == nil || *closedRank >= *workingRank {
		t.Fatalf("listed closed worker rank (%v) must precede working worker rank (%v)", closedRank, workingRank)
	}

	// 3. Failing control: OFFSET paging over mutable SQL attention order duplicates or skips a moved worker.
	fresh := build45WorkerFixture()
	freshReaders := &recordrelations.Readers{}
	Bind(freshReaders, Deps{SessionID: "sess-1", Workers: fresh})
	freshConn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Broker: recordsBroker{freshReaders},
		Budget: noBudget{},
	})
	if err != nil {
		t.Fatalf("open fresh reader: %v", err)
	}
	defer func() { _ = freshConn.Close() }()
	runFresh := func(q string) []string {
		cur, err := freshConn.Execute(q, shell.Parameters{})
		if err != nil {
			t.Fatalf("fresh %q: %v", q, err)
		}
		defer func() { _ = cur.Close() }()
		var ids []string
		for {
			row, err := cur.Next()
			if err != nil {
				t.Fatalf("fresh next: %v", err)
			}
			if row == nil {
				break
			}
			ids = append(ids, row[0].(string))
		}
		return ids
	}
	att1 := runFresh("SELECT worker_id FROM workers ORDER BY attention_rank IS NULL, attention_rank, updated_at, worker_id LIMIT 20 OFFSET 0")
	fresh.workers[7].State = api.WorkerStateAsking // jumps from idle into top 20
	att2 := runFresh("SELECT worker_id FROM workers ORDER BY attention_rank IS NULL, attention_rank, updated_at, worker_id LIMIT 20 OFFSET 20")
	att3 := runFresh("SELECT worker_id FROM workers ORDER BY attention_rank IS NULL, attention_rank, updated_at, worker_id LIMIT 20 OFFSET 40")
	offsetSeen := map[string]int{}
	for _, page := range [][]string{att1, att2, att3} {
		for _, id := range page {
			offsetSeen[id]++
		}
	}
	duplicates := 0
	for _, c := range offsetSeen {
		if c > 1 {
			duplicates++
		}
	}
	if duplicates == 0 && len(offsetSeen) == 45 {
		t.Fatal("control failed: SQL OFFSET paging over mutable attention order should duplicate or skip a moved worker")
	}
}

func TestWorkerPathsTouchedByRoundDistinguishesUnchangedClearedAndRestarted(t *testing.T) {
	ctx := t.Context()
	touches := workerworkspace.NewTouchLedger()

	// Round 1: began fresh, read src/only_read.go (never recorded in TouchLedger),
	// and wrote 12 files (> board display cap).
	touches.BeginJob("job-r1")
	for i := 0; i < 12; i++ {
		touches.RecordTouch("job-r1", layeredfs.QualifiedPath{RootID: "root-a", Rel: fmt.Sprintf("src/r1_%02d.go", i)}, nil, "")
	}

	// Round 2 (same worker): wrote two files including one with a trailing space.
	touches.BeginJob("job-r2")
	touches.RecordTouch("job-r2", layeredfs.QualifiedPath{RootID: "root-a", Rel: "src/r2_only.go"}, nil, "")
	touches.RecordTouch("job-r2", layeredfs.QualifiedPath{RootID: "root-a", Rel: "src/trailing "}, nil, "")

	// Round 3: running round with zero writes -> empty, complete (no gap).
	touches.BeginJob("job-r3-clean")

	// Round 4: cleared round -> empty, incomplete (gap).
	touches.BeginJob("job-r4-cleared")
	touches.RecordTouch("job-r4-cleared", layeredfs.QualifiedPath{RootID: "root-a", Rel: "src/gone.go"}, nil, "")
	touches.ClearJob("job-r4-cleared")

	// Round 5: resumed under same job ID after restart (no BeginJob in this ledger),
	// then writes a file -> returns known write AND reports a gap.
	touches.RecordTouch("job-r5-restarted", layeredfs.QualifiedPath{RootID: "root-a", Rel: "src/after_restart.go"}, nil, "")

	src := &stubWorkerSource{
		workers: []api.BoardWorker{
			{WorkerID: "w-1", Name: "scout", LatestJobID: "job-r2", ReadPaths: []string{"src/only_read.go"}},
		},
		tasks: []api.WorkerTask{
			{ID: "job-r1", WorkerRecordID: "w-1", WorkspaceRootID: "root-a"},
			{ID: "job-r2", WorkerRecordID: "w-1", WorkspaceRootID: "root-a"},
			{ID: "job-r3-clean", WorkerRecordID: "w-1", WorkspaceRootID: "root-a"},
			{ID: "job-r4-cleared", WorkerRecordID: "w-1", WorkspaceRootID: "root-a"},
			{ID: "job-r5-restarted", WorkerRecordID: "w-1", WorkspaceRootID: "root-a"},
		},
		touches: touches,
	}

	readers := &recordrelations.Readers{}
	Bind(readers, Deps{
		RootSessionID: "sess-1",
		Workers:       src,
	})
	rows, gaps, err := readers.WorkerPaths(ctx, recordrelations.Request{})
	if err != nil {
		t.Fatalf("WorkerPaths: %v", err)
	}

	byTask := map[string][]string{}
	for _, r := range rows {
		if r.Kind == "read" {
			t.Fatalf("unexpected kind=read row in worker_paths: %+v", r)
		}
		if r.Kind == "touched" {
			byTask[r.TaskId] = append(byTask[r.TaskId], r.Path)
		}
	}
	if len(byTask["job-r1"]) != 12 {
		t.Fatalf("job-r1 touched paths = %d (%v), want all 12 written paths", len(byTask["job-r1"]), byTask["job-r1"])
	}
	if len(byTask["job-r2"]) != 2 || byTask["job-r2"][0] != "src/r2_only.go" || byTask["job-r2"][1] != "src/trailing " {
		t.Fatalf("job-r2 touched paths = %q, want [\"src/r2_only.go\" \"src/trailing \"]", byTask["job-r2"])
	}
	if len(byTask["job-r3-clean"]) != 0 {
		t.Fatalf("job-r3-clean touched paths = %v, want empty", byTask["job-r3-clean"])
	}
	if len(byTask["job-r4-cleared"]) != 0 {
		t.Fatalf("job-r4-cleared touched paths = %v, want empty", byTask["job-r4-cleared"])
	}
	if len(byTask["job-r5-restarted"]) != 1 || byTask["job-r5-restarted"][0] != "src/after_restart.go" {
		t.Fatalf("job-r5-restarted touched paths = %v, want [src/after_restart.go]", byTask["job-r5-restarted"])
	}

	gapSubjects := map[string]recordrelations.IncompleteReason{}
	for _, g := range gaps {
		gapSubjects[g.Subject] = g.Reason
	}
	if len(gapSubjects) != 2 || gapSubjects["job-r4-cleared"] != recordrelations.ReasonNotRetained || gapSubjects["job-r5-restarted"] != recordrelations.ReasonNotRetained {
		t.Fatalf("gaps = %+v, want not_retained gaps only for job-r4-cleared and job-r5-restarted", gaps)
	}
}

func TestWorkerTouchedPathsKeepTheirRootsAfterLabelsChange(t *testing.T) {
	ledger := workerworkspace.NewTouchLedger()
	ledger.BeginJob("job")
	roots := []projectroot.RootRef{{ID: "a", Label: "first", IsPrimary: true}, {ID: "b", Label: "old"}}
	for _, root := range roots {
		ledger.RecordTouch("job", layeredfs.QualifiedPath{RootID: root.ID, Rel: "same.txt"}, roots, "a")
	}
	roots[1].Label = "new"
	roots = append(roots, projectroot.RootRef{ID: "c", Label: "old"})
	src := &stubWorkerSource{touches: ledger, tasks: []api.WorkerTask{{ID: "job", WorkspaceRootID: "a"}}}
	for _, tc := range []struct {
		reach map[string]bool
		want  []string
	}{
		{nil, []string{"a", "b"}},
		{map[string]bool{"b": true}, []string{"b"}},
		{map[string]bool{"c": true}, nil},
	} {
		d := Deps{RootSessionID: "session", Workers: src, Roots: roots, VisibleRoots: tc.reach}
		rows, gaps, err := d.readWorkerPaths(t.Context(), recordrelations.Request{})
		if err != nil || (len(gaps) > 0) != (tc.reach != nil) {
			t.Fatalf("reach %v gaps %+v error %v", tc.reach, gaps, err)
		}
		var got []string
		for _, row := range rows {
			if row.Path != "same.txt" || row.RootId == nil {
				t.Fatalf("lost identity: %+v", row)
			}
			got = append(got, *row.RootId)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("reach %v got %v want %v", tc.reach, got, tc.want)
		}
	}
}

type testOverlayGapSource struct {
	entries []OverlayPathEntry
}

func (s testOverlayGapSource) OverlayPaths(_ context.Context, _, _, _ string) ([]OverlayPathEntry, []recordrelations.Incomplete, error) {
	return s.entries, nil, nil
}

func TestRecordReadersReportGapsAndUseNullForUnknownFields(t *testing.T) {
	// 1. Workers: missing CreatedAt/UpdatedAt/ClosedAt stay NULL (never guessed),
	// unknown state gets NULL attention_rank (never idle's rank), and unnamed-ID
	// worker produces an unreadable gap.
	wSrc := &stubWorkerSource{
		workers: []api.BoardWorker{
			{WorkerID: "w-unknown", Name: "u", AgentType: "implementer", State: api.WorkerState("mystery")},
			{WorkerID: "w-closed", Name: "c", AgentType: "implementer", State: api.WorkerStateClosed, UpdatedAt: "2026-12-22T00:00:00Z"},
			{Name: "no-id", State: api.WorkerStateIdle},
		},
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: wSrc})

	wRows, wGaps, err := readers.Workers(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("Workers err = %v", err)
	}
	if len(wRows) != 2 || len(wGaps) != 1 || wGaps[0].Reason != recordrelations.ReasonUnreadable {
		t.Fatalf("Workers = (%d rows, gaps=%+v), want 2 rows and 1 unreadable gap", len(wRows), wGaps)
	}
	byID := map[string]recordrelations.WorkersRow{}
	for _, r := range wRows {
		byID[r.WorkerId] = r
	}
	if u := byID["w-unknown"]; u.AttentionRank != nil || u.StartedAt != nil || u.UpdatedAt != nil || u.EndedAt != nil {
		t.Fatalf("w-unknown = %+v, want nil attention_rank/started_at/updated_at/ended_at", u)
	}
	if c := byID["w-closed"]; c.StartedAt != nil || c.EndedAt != nil || c.UpdatedAt == nil {
		t.Fatalf("w-closed = %+v, want nil started_at/ended_at and non-nil updated_at", c)
	}

	// 2. WorkerReports: ReportEvaluated reflects stored Result.ReportEvaluated,
	// and RowUntrusted tracks untrusted worker text rather than ReportEvaluated.
	wSrc.tasks = []api.WorkerTask{
		{
			ID:     "t-uneval-with-text",
			Status: api.WorkerStatusComplete,
			Result: &api.WorkerResult{
				ReportEvaluated:  false,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "worker prose"},
			},
		},
		{
			ID:     "t-eval-no-text",
			Status: api.WorkerStatusComplete,
			Result: &api.WorkerResult{
				ReportEvaluated:  true,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
			},
		},
		{
			ID:     "t-eval-no-report",
			Status: api.WorkerStatusComplete,
			Result: &api.WorkerResult{
				ReportEvaluated: true,
			},
		},
	}
	rRows, _, err := readers.WorkerReports(t.Context(), recordrelations.Request{})
	if err != nil || len(rRows) != 3 {
		t.Fatalf("WorkerReports = (%+v, err=%v), want 3 rows", rRows, err)
	}
	repByID := map[string]recordrelations.WorkerReportsRow{}
	for _, r := range rRows {
		repByID[r.TaskId] = r
	}
	if r := repByID["t-uneval-with-text"]; r.ReportEvaluated != 0 || !r.RowUntrusted {
		t.Fatalf("t-uneval-with-text = (evaluated=%d, untrusted=%v), want (0, true)", r.ReportEvaluated, r.RowUntrusted)
	}
	if r := repByID["t-eval-no-text"]; r.ReportEvaluated != 1 || r.RowUntrusted {
		t.Fatalf("t-eval-no-text = (evaluated=%d, untrusted=%v), want (1, false)", r.ReportEvaluated, r.RowUntrusted)
	}
	if r := repByID["t-eval-no-report"]; r.ReportEvaluated != 1 || r.RowUntrusted || r.LegStatus != api.WorkerLegUnreported {
		t.Fatalf("t-eval-no-report = (evaluated=%d, untrusted=%v, leg_status=%q), want (1, false, %q)", r.ReportEvaluated, r.RowUntrusted, r.LegStatus, api.WorkerLegUnreported)
	}

	// 3. OverlayPaths: entry with empty fields reports unreadable gap rather than
	// disappearing silently.
	oReaders := &recordrelations.Readers{}
	Bind(oReaders, Deps{
		SessionID: "sess-1",
		Overlays: testOverlayGapSource{entries: []OverlayPathEntry{
			{OverlayID: "ov-1", WorkerID: "w-1", RootID: "r-1", Path: "a.go", ChangeKind: "modified", Complete: true},
			{OverlayID: "", WorkerID: "w-1", RootID: "r-1", Path: "b.go", ChangeKind: "modified", Complete: true},
		}},
	})
	oRows, oGaps, err := oReaders.OverlayPaths(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("OverlayPaths err = %v", err)
	}
	if len(oRows) != 1 || len(oGaps) != 1 || oGaps[0].Reason != recordrelations.ReasonUnreadable {
		t.Fatalf("OverlayPaths = (%d rows, gaps=%+v), want 1 row and 1 unreadable gap", len(oRows), oGaps)
	}
}

func TestWorkerAssignmentUsesTheLastRound(t *testing.T) {
	src := &stubWorkerSource{
		workers: []api.BoardWorker{{WorkerID: "worker"}},
		records: []workerrecords.Worker{{ID: "worker", Files: []string{"plan.go"}}},
	}
	d := Deps{Workers: src}
	check := func(want string) {
		t.Helper()
		rows, _, err := d.readWorkers(t.Context(), recordrelations.Request{})
		if err != nil || len(rows) != 1 || rows[0].Files == nil || *rows[0].Files != want {
			t.Fatalf("read %+v, %v, want files %s", rows, err, want)
		}
	}
	check(`["plan.go"]`)
	src.workers[0].LatestJobID = "last"
	if rows, _, err := d.readWorkers(t.Context(), recordrelations.Request{}); err == nil || len(rows) != 0 {
		t.Errorf("missing job supplied a worker assignment: %+v, %v", rows, err)
	}
	src.tasks = []api.WorkerTask{{ID: "last", Files: []string{"chosen.go"}}}
	check(`["chosen.go"]`)
	src.tasks[0].Files = []string{}
	check(`[]`)
	src.tasks[0].Files = nil
	check(`[]`)
}

func TestStoppedJobCannotReadSuccessorInstructions(t *testing.T) {
	src := build45WorkerFixture()
	const wid = "w-01"
	src.stops = map[string]*workerrecords.JobStop{"old": {MessageSeq: 1}}
	src.rounds[wid] = []workerrecords.Round{{Ordinal: 1}}
	src.messages[wid] = []workerrecords.Message{
		{Seq: 1, RoundOrdinal: 1, RecipientRole: workerrecords.RoleWorker, Body: "first"},
		{Seq: 2, RoundOrdinal: 1, RecipientRole: workerrecords.RoleWorker, Body: "second"},
	}
	src.states = map[string]map[int64]workerrecords.MessageState{wid: {1: {Read: api.WorkerMessageReadStateUnread}, 2: {Read: api.WorkerMessageReadStateUnread}}}
	for _, tc := range []struct {
		job  string
		want int
	}{{"old", 1}, {"new", 2}} {
		d := Deps{SessionID: "child", RootSessionID: "root", Workers: src, IsWorker: true, WorkerID: wid, WorkerJobID: tc.job}
		rows, _, err := d.readWorkerRounds(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "rounds", err)
		count, err := d.unreadForReader(t.Context(), wid)
		testutil.FailErr(t, "unread", err)
		if count != int64(tc.want) || len(rows) != tc.want || *rows[tc.want-1].Seq != int64(tc.want) {
			t.Fatalf("%s saw unread=%d rows=%+v", tc.job, count, rows)
		}
	}
}
