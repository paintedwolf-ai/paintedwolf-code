package coordinationrecords

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerSource struct {
	workers      []api.BoardWorker
	tasks        []api.WorkerTask
	records      []workerrecords.Worker
	rounds       map[string][]workerrecords.Round
	roundChanges map[string]workerstate.ResultChange
	messages     map[string][]workerrecords.Message
	reservations []api.BoardReservationEntry
}

func (s *stubWorkerSource) BoardWorkers(_ context.Context, _ string) ([]api.BoardWorker, error) {
	return s.workers, nil
}
func (s *stubWorkerSource) WorkerTasks(_ context.Context, _ string) ([]api.WorkerTask, error) {
	return s.tasks, nil
}
func (s *stubWorkerSource) WorkerRecords(_ context.Context, _ string) ([]workerrecords.Worker, error) {
	return s.records, nil
}
func (s *stubWorkerSource) WorkerRounds(_ context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, map[string]workerstate.ResultChange, error) {
	changes := make(map[string]workerstate.ResultChange, len(s.rounds[workerID]))
	for _, r := range s.rounds[workerID] {
		if r.ResultID != "" {
			if c, ok := s.roundChanges[r.ResultID]; ok {
				changes[r.ResultID] = c
			} else if r.CheckpointID != "" {
				changes[r.ResultID] = workerstate.ResultChangeOpen
			}
		}
	}
	return s.rounds[workerID], s.messages[workerID], changes, nil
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
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (recordsBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

func (recordsBroker) Publish(_ context.Context, _ []string, fn func() error) error { return fn() }

type noBudget struct{}

func (noBudget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

// Reference roster model helpers (the expected order, stated separately).
func refSortWorkersAttention(rows []recordrelations.WorkersRow) []recordrelations.WorkersRow {
	out := slices.Clone(rows)
	sort.Slice(out, func(i, j int) bool {
		ai, aj := out[i].AttentionRank, out[j].AttentionRank
		if (ai == nil) != (aj == nil) {
			return ai != nil
		}
		if ai != nil && *ai != *aj {
			return *ai < *aj
		}
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt < out[j].UpdatedAt
		}
		return out[i].WorkerId < out[j].WorkerId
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

// TestPackBoardFieldTableParity validates packBoardFieldTable and verifies
// stable worker IDs are never substituted with display names.
func TestPackBoardFieldTableParity(t *testing.T) {
	if len(packBoardFieldTable) == 0 {
		t.Fatal("packBoardFieldTable must not be empty")
	}
	for _, entry := range packBoardFieldTable {
		if len(entry.Levels) == 0 {
			t.Errorf("field %s has no detail levels", entry.Field)
		}
		if entry.NotNeeded != "" {
			continue
		}
		if entry.Relation == "" || entry.Column == "" {
			t.Errorf("field %s must name either (relation, column) or not-needed reason", entry.Field)
		}
	}

	src := build45WorkerFixture()
	// Add a worker with empty WorkerID and no matching record: must NOT fall back to display Name.
	src.workers = append(src.workers, api.BoardWorker{Name: "display-only-no-id", State: api.WorkerStateIdle})

	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})

	rows, _, err := readers.Workers(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read workers: %v", err)
	}
	if len(rows) != 45 {
		t.Fatalf("got %d workers, want 45 (unnamed-id worker must be skipped, not keyed by display name)", len(rows))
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
	_, rest, _ := strings.Cut(objects[i].SQL, "answers to 4: ")
	condition, _, found := strings.Cut(rest, " */")
	if !found {
		t.Fatalf("no condition in %s", objects[i].SQL)
	}
	for asked, want := range map[string][]int64{"4": {5}, "3": {5}, "40": {6}, "5": nil} {
		cur, err := conn.Execute("SELECT seq FROM worker_rounds WHERE "+strings.Replace(condition, "value=4", "value="+asked, 1)+" ORDER BY seq", shell.Parameters{})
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

	// 2. Actual SQL attention query matches independent reference model row-for-row.
	sqlAttention := queryIDs(
		"SELECT worker_id FROM workers ORDER BY attention_rank IS NULL, attention_rank, updated_at, worker_id LIMIT 20",
		shell.Parameters{},
	)
	rawRows, _, err := readers.Workers(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read workers for oracle: %v", err)
	}
	refOrdered := refSortWorkersAttention(rawRows)[:20]
	for i, want := range refOrdered {
		if sqlAttention[i] != want.WorkerId {
			t.Fatalf("SQL attention[%d]=%q, oracle=%q", i, sqlAttention[i], want.WorkerId)
		}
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
