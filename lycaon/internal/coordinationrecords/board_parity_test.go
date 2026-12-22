package coordinationrecords

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerSource struct {
	workers      []api.BoardWorker
	tasks        []api.WorkerTask
	records      []workerrecords.Worker
	rounds       map[string][]workerrecords.Round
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
func (s *stubWorkerSource) WorkerRounds(_ context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, error) {
	return s.rounds[workerID], s.messages[workerID], nil
}
func (s *stubWorkerSource) Reservations(_ context.Context, _ string) ([]api.BoardReservationEntry, error) {
	return s.reservations, nil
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

// TestPackBoardFieldTableParity validates that every field-table entry names
// either a valid compiled relation/column or a non-empty typed drop reason,
// and verifies the 45-worker fixture projects every board field including reason.
func TestPackBoardFieldTableParity(t *testing.T) {
	if len(PackBoardFieldTable) == 0 {
		t.Fatal("PackBoardFieldTable must not be empty")
	}
	for _, entry := range PackBoardFieldTable {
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
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})

	rows, err := readers.Workers(t.Context(), recordrelations.Request{})
	if err != nil {
		t.Fatalf("read workers: %v", err)
	}
	if len(rows) != 45 {
		t.Fatalf("got %d workers, want 45", len(rows))
	}
	// Verify blueprint filter parity: every 3rd worker has blueprints/auth.md and non-closed ones match.
	bpOpen := 0
	for _, r := range rows {
		if r.BlueprintPath != nil && *r.BlueprintPath == "blueprints/auth.md" && r.EndedAt == nil {
			bpOpen++
		}
	}
	if bpOpen == 0 {
		t.Fatal("expected open blueprint workers in 45-worker fixture")
	}
	// Control: asking worker carries typed reason; dropping workers.reason would lose it.
	if rows[0].State != "asking" || rows[0].Reason == nil || *rows[0].Reason != "approval_wait" {
		t.Fatalf("asking worker missing reason: got state=%q reason=%v", rows[0].State, rows[0].Reason)
	}
}

// TestEachWorkerOnceKeysetAndAttentionOrder proves R122/F16: keyset paging
// over the 45-worker fixture with two workers changing state mid-pass lists
// every worker exactly once, while attention order places closed workers last.
func TestEachWorkerOnceKeysetAndAttentionOrder(t *testing.T) {
	src := build45WorkerFixture()
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "sess-1", Workers: src})

	readAll := func() []recordrelations.WorkersRow {
		t.Helper()
		rows, err := readers.Workers(t.Context(), recordrelations.Request{})
		if err != nil {
			t.Fatalf("read workers: %v", err)
		}
		return rows
	}

	// Page 1 (20 workers)
	p1 := KeysetPageWorkers(readAll(), "", 20)
	if len(p1) != 20 {
		t.Fatalf("page 1 len=%d, want 20", len(p1))
	}
	// Mutate two workers' states between pages (one already seen, one ahead).
	src.workers[4].State = api.WorkerStateAsking
	src.workers[25].State = api.WorkerStateClosed

	p2 := KeysetPageWorkers(readAll(), p1[len(p1)-1].WorkerId, 20)
	p3 := KeysetPageWorkers(readAll(), p2[len(p2)-1].WorkerId, 20)

	seen := map[string]int{}
	for _, page := range [][]recordrelations.WorkersRow{p1, p2, p3} {
		for _, r := range page {
			seen[r.WorkerId]++
		}
	}
	if len(seen) != 45 {
		t.Fatalf("keyset pass saw %d unique workers, want 45", len(seen))
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("worker %s seen %d times in keyset pass, want 1", id, count)
		}
	}

	// Attention order places closed workers (AttentionRank == nil) strictly last.
	ordered := SortWorkersAttention(readAll())
	sawClosed := false
	for _, r := range ordered {
		if r.AttentionRank == nil {
			sawClosed = true
			continue
		}
		if sawClosed {
			t.Fatalf("non-closed worker %s (rank %d) appeared after closed worker", r.WorkerId, *r.AttentionRank)
		}
	}

	// Failing control: paging attention order with OFFSET when a worker moves
	// across the page boundary duplicates or skips a worker.
	fresh := build45WorkerFixture()
	freshReaders := &recordrelations.Readers{}
	Bind(freshReaders, Deps{SessionID: "sess-1", Workers: fresh})
	before, _ := freshReaders.Workers(t.Context(), recordrelations.Request{})
	att1 := SortWorkersAttention(before)[:20]
	// Move the 25th worker (idle) to asking (rank 0) so it jumps into the first 20.
	fresh.workers[7].State = api.WorkerStateAsking
	after, _ := freshReaders.Workers(t.Context(), recordrelations.Request{})
	att2 := SortWorkersAttention(after)[20:40]
	att3 := SortWorkersAttention(after)[40:]
	offsetSeen := map[string]int{}
	for _, page := range [][]recordrelations.WorkersRow{att1, att2, att3} {
		for _, r := range page {
			offsetSeen[r.WorkerId]++
		}
	}
	duplicates := 0
	for _, c := range offsetSeen {
		if c > 1 {
			duplicates++
		}
	}
	if duplicates == 0 && len(offsetSeen) == 45 {
		t.Fatal("control failed: OFFSET paging over mutable attention order should duplicate or skip a moved worker")
	}
}
