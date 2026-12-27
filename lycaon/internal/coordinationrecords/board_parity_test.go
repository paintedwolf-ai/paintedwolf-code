package coordinationrecords

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerSource struct {
	workers      []api.BoardWorker
	tasks        []api.WorkerTask
	records      []workerrecords.Worker
	rounds       map[string][]workerrecords.Round
	messages     map[string][]workerrecords.Message
	touches      *workerworkspace.TouchLedger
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
func (s *stubWorkerSource) WorkerTouchedPaths(_ context.Context, jobID string) ([]layeredfs.QualifiedPath, bool, error) {
	if s.touches == nil {
		return nil, true, nil
	}
	paths, complete := s.touches.Lookup(jobID)
	return paths, complete, nil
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

// boardFieldHome maps one pack_board result field at its detail levels to the
// record relation and column that project it, or the typed reason it is not
// needed as a stored column.
type boardFieldHome struct {
	Section   string
	Field     string
	Levels    []api.BoardDetailLevel
	Relation  string
	Column    string
	NotNeeded string
	DerivedBy string
}

var (
	allBoardLevels    = api.AllBoardDetailLevelValues()
	workerBoardLevels = api.BoardDetailLevelListsWorkersValues()
	forensicOnly      = []api.BoardDetailLevel{api.BoardDetailLevelForensic}
)

// packBoardFieldTable is the typed mapping of every field returned by
// pack_board across status, compact, full, and forensic detail levels.
var packBoardFieldTable = []boardFieldHome{
	// View envelope
	{Section: "view", Field: "session_id", Levels: allBoardLevels, NotNeeded: "internal_scope"},
	{Section: "view", Field: "summary", Levels: allBoardLevels, NotNeeded: "derived_from_typed_rows", DerivedBy: "tasks,requirements,overlay_conflicts"},
	{Section: "view", Field: "pack_content_hash", Levels: allBoardLevels, NotNeeded: "wait_or_subscribe_change"},
	{Section: "view", Field: "detail_level", Levels: allBoardLevels, NotNeeded: "query_projection"},
	{Section: "view", Field: "board", Levels: allBoardLevels, NotNeeded: "orientation_push"},
	{Section: "view", Field: "board_chars", Levels: allBoardLevels, NotNeeded: "limit_and_coverage"},
	{Section: "view", Field: "truncated", Levels: allBoardLevels, NotNeeded: "limit_and_coverage"},
	{Section: "view", Field: "truncated_sections", Levels: allBoardLevels, NotNeeded: "limit_and_coverage"},
	{Section: "view", Field: "generated_at", Levels: allBoardLevels, NotNeeded: "computed_at_read"},
	{Section: "view", Field: "now_line", Levels: allBoardLevels, Relation: "calendar", Column: "time"},

	// Repository and Git
	{Section: "repo", Field: "repo.languages", Levels: allBoardLevels, Relation: "files", Column: "lang"},
	{Section: "repo", Field: "repo.file_count", Levels: allBoardLevels, Relation: "files", Column: "path"},
	{Section: "repo", Field: "repo.layout", Levels: allBoardLevels, Relation: "files", Column: "path"},
	{Section: "repo", Field: "repo.generated_at", Levels: allBoardLevels, Relation: "snapshot", Column: "generated_at"},
	{Section: "repo", Field: "repo.refreshing", Levels: allBoardLevels, Relation: "snapshot", Column: "refreshing"},
	// repo.incomplete is signaled by the existence of a coverage row, not a column.
	{Section: "repo", Field: "repo.incomplete", Levels: allBoardLevels, NotNeeded: "row_existence", DerivedBy: "coverage"},
	{Section: "git", Field: "git.branch", Levels: allBoardLevels, Relation: "git_refs", Column: "name"},
	{Section: "git", Field: "git.head_short", Levels: allBoardLevels, Relation: "git_refs", Column: "sha"},
	{Section: "git", Field: "git.dirty", Levels: allBoardLevels, Relation: "git_status", Column: "worktree_status"},
	{Section: "git", Field: "git.staged_count", Levels: allBoardLevels, Relation: "git_status", Column: "index_status"},
	{Section: "git", Field: "git.unstaged_count", Levels: allBoardLevels, Relation: "git_status", Column: "worktree_status"},
	{Section: "git", Field: "git.recent_commits", Levels: allBoardLevels, Relation: "git_commits", Column: "sha"},
	{Section: "git", Field: "git.worktree.branch", Levels: allBoardLevels, Relation: "git_worktree", Column: "branch"},
	{Section: "git", Field: "git.worktree.base_branch", Levels: allBoardLevels, Relation: "git_worktree", Column: "base_branch"},
	{Section: "git", Field: "git.worktree.ahead_of_base", Levels: allBoardLevels, Relation: "git_worktree", Column: "ahead_of_base"},
	{Section: "git", Field: "git.worktree.behind_base", Levels: allBoardLevels, Relation: "git_worktree", Column: "behind_base"},

	// Workers
	{Section: "workers", Field: "workers.worker_id", Levels: workerBoardLevels, Relation: "workers", Column: "worker_id"},
	{Section: "workers", Field: "workers.name", Levels: workerBoardLevels, Relation: "workers", Column: "name"},
	{Section: "workers", Field: "workers.agent_type", Levels: workerBoardLevels, Relation: "workers", Column: "agent_type"},
	{Section: "workers", Field: "workers.child_session_id", Levels: workerBoardLevels, Relation: "workers", Column: "child_session_id"},
	{Section: "workers", Field: "workers.latest_job_id", Levels: workerBoardLevels, Relation: "workers", Column: "latest_task_id"},
	{Section: "workers", Field: "workers.round", Levels: workerBoardLevels, Relation: "worker_rounds", Column: "round"},
	{Section: "workers", Field: "workers.scope_mode", Levels: workerBoardLevels, Relation: "worker_rounds", Column: "scope_mode"},
	{Section: "workers", Field: "workers.workspace_state", Levels: workerBoardLevels, Relation: "workers", Column: "workspace_state"},
	{Section: "workers", Field: "workers.state", Levels: workerBoardLevels, Relation: "workers", Column: "state"},
	{Section: "workers", Field: "workers.reason", Levels: workerBoardLevels, Relation: "workers", Column: "reason"},
	{Section: "workers", Field: "workers.state_label", Levels: workerBoardLevels, NotNeeded: "typed_column", DerivedBy: "workers.state,workers.reason"},
	{Section: "workers", Field: "workers.about", Levels: workerBoardLevels, Relation: "workers", Column: "about"},
	{Section: "workers", Field: "workers.parked_reason", Levels: workerBoardLevels, Relation: "workers", Column: "parked_reason"},
	{Section: "workers", Field: "workers.parked_until_at", Levels: workerBoardLevels, Relation: "workers", Column: "parked_until"},
	{Section: "workers", Field: "workers.result_handle", Levels: workerBoardLevels, Relation: "worker_rounds", Column: "result_handle"},
	{Section: "workers", Field: "workers.disposition_label", Levels: workerBoardLevels, NotNeeded: "typed_column", DerivedBy: "worker_details.disposition"},
	{Section: "workers", Field: "workers.workspace_label", Levels: workerBoardLevels, NotNeeded: "typed_column", DerivedBy: "workers.workspace_state"},
	{Section: "workers", Field: "workers.unread_message_count", Levels: workerBoardLevels, Relation: "workers", Column: "unread_messages"},
	{Section: "workers", Field: "workers.updated_at", Levels: workerBoardLevels, Relation: "workers", Column: "updated_at"},
	{Section: "workers", Field: "workers.read_paths", Levels: workerBoardLevels, Relation: "worker_paths", Column: "path"},
	{Section: "workers", Field: "workers.read_omitted", Levels: workerBoardLevels, NotNeeded: "derived_count", DerivedBy: "worker_paths"},
	{Section: "workers", Field: "workers.changed", Levels: workerBoardLevels, Relation: "overlay_paths", Column: "path"},
	{Section: "workers", Field: "workers.reservations", Levels: workerBoardLevels, Relation: "path_reservations", Column: "path"},
	{Section: "workers", Field: "workers.attention_rank", Levels: workerBoardLevels, Relation: "workers", Column: "attention_rank"},
	{Section: "workers", Field: "workers.blueprint_path", Levels: workerBoardLevels, Relation: "workers", Column: "blueprint_path"},

	// Active workflow run
	{Section: "workflow_run", Field: "active_workflow_run.id", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "id"},
	{Section: "workflow_run", Field: "active_workflow_run.workflow_id", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "workflow_id"},
	{Section: "workflow_run", Field: "active_workflow_run.workflow_version", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "workflow_version"},
	{Section: "workflow_run", Field: "active_workflow_run.current_phase", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "current_phase"},
	{Section: "workflow_run", Field: "active_workflow_run.parent_run_id", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "parent_run_id"},
	{Section: "workflow_run", Field: "active_workflow_run.revision", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "revision"},
	{Section: "workflow_run", Field: "active_workflow_run.pause_reason", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "pause_reason"},
	{Section: "workflow_run", Field: "active_workflow_run.attach_policy", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "attach_policy"},
	{Section: "workflow_run", Field: "active_workflow_run.blueprint_path", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "blueprint_path"},
	{Section: "workflow_run", Field: "active_workflow_run.start_message_id", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "start_message_id"},
	{Section: "workflow_run", Field: "active_workflow_run.end_message_id", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "end_message_id"},
	{Section: "workflow_run", Field: "active_workflow_run.failure.code", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "failure_code"},
	{Section: "workflow_run", Field: "active_workflow_run.failure.phase", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "failure_phase"},
	{Section: "workflow_run", Field: "active_workflow_run.failure.stage", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "failure_stage"},
	{Section: "workflow_run", Field: "active_workflow_run.failure.retryable", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "failure_retryable"},
	{Section: "workflow_run", Field: "active_workflow_run.failure.message", Levels: workerBoardLevels, Relation: "workflow_run_details", Column: "failure_message"},

	// Cost
	{Section: "cost", Field: "cost.estimated_nano_usd", Levels: allBoardLevels, Relation: "costs", Column: "estimated_nano_usd"},
	{Section: "cost", Field: "cost.token_totals", Levels: allBoardLevels, Relation: "costs", Column: "prompt_tokens"},
	{Section: "cost", Field: "cost.cache_savings", Levels: allBoardLevels, Relation: "costs", Column: "cache_savings_nano_usd"},
	{Section: "cost", Field: "cost.estimate_coverage", Levels: allBoardLevels, Relation: "costs", Column: "estimate_coverage"},
	{Section: "cost", Field: "cost.unpriced_tokens", Levels: allBoardLevels, Relation: "costs", Column: "unpriced_tokens"},
	{Section: "cost", Field: "cost.unknown_calls", Levels: allBoardLevels, Relation: "costs", Column: "unknown_calls"},
	{Section: "cost", Field: "cost.unknown_charged_calls", Levels: allBoardLevels, Relation: "costs", Column: "unknown_charged_calls"},
	{Section: "cost", Field: "cost.host_measured_tokens", Levels: allBoardLevels, Relation: "costs", Column: "host_measured_tokens"},
	{Section: "cost", Field: "cost.pricing_provenance", Levels: allBoardLevels, Relation: "cost_pricing", Column: "source"},

	// Forensic worker reports and paths
	{Section: "forensic", Field: "forensic_workers.notice", Levels: forensicOnly, NotNeeded: "constant_text"},
	{Section: "forensic", Field: "forensic_workers.tasks.completion_report", Levels: forensicOnly, Relation: "worker_reports", Column: "leg_status"},
	// Gap to fill before pack_board removal: overlay_paths carries change_kind per
	// path, and no existing relation exposes per-file line insertion/deletion counts
	// for an unlanded worker overlay.
	{Section: "forensic", Field: "forensic_workers.tasks.change_report.diff_stat", Levels: forensicOnly, NotNeeded: "gap_before_pack_board_removal", DerivedBy: "overlay_paths"},
	{Section: "forensic", Field: "forensic_workers.tasks.failure", Levels: forensicOnly, Relation: "worker_reports", Column: "failure"},
	{Section: "forensic", Field: "forensic_workers.tasks.error", Levels: forensicOnly, Relation: "worker_reports", Column: "error"},
	{Section: "forensic", Field: "forensic_workers.tasks.touched_paths", Levels: forensicOnly, Relation: "worker_paths", Column: "path"},
	{Section: "forensic", Field: "forensic_workers.tasks.scope.paths", Levels: forensicOnly, Relation: "worker_paths", Column: "path"},
	{Section: "forensic", Field: "forensic_workers.tasks.files", Levels: forensicOnly, Relation: "worker_paths", Column: "path"},
}

// nonRecordRelationColumns lists root/built-in relations that live outside the
// generated recordrelations catalog.
var nonRecordRelationColumns = map[string][]string{
	"calendar": {"time"},
	"files":    {"lang", "path"},
	"snapshot": {"generated_at", "refreshing"},
}

// TestPackBoardFieldTableParity validates packBoardFieldTable against generated
// record relations and verifies stable worker IDs are never substituted with
// display names.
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
			continue
		}
		if rel, ok := recordrelations.Lookup(entry.Relation); ok {
			if !slices.Contains(rel.Columns, entry.Column) {
				t.Errorf("field %s names unknown column %s.%s (valid columns: %v)", entry.Field, entry.Relation, entry.Column, rel.Columns)
			}
			continue
		}
		if cols, ok := nonRecordRelationColumns[entry.Relation]; ok {
			if !slices.Contains(cols, entry.Column) {
				t.Errorf("field %s names unknown column %s.%s (valid columns: %v)", entry.Field, entry.Relation, entry.Column, cols)
			}
			continue
		}
		t.Errorf("field %s names unknown relation %q", entry.Field, entry.Relation)
	}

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

	// A reply names the message it answers as a JSON array.
	src.rounds["w-01"] = []workerrecords.Round{{Ordinal: 1}}
	src.messages["w-01"] = []workerrecords.Message{
		{Seq: 4, RoundOrdinal: 1, SenderRole: workerrecords.RoleCoordinator, Body: "q", CreatedAt: "2026-12-22T00:00:00Z"},
		{Seq: 5, RoundOrdinal: 1, SenderRole: workerrecords.RoleWorker, Body: "a", ReplyToSeq: 4, CreatedAt: "2026-12-22T00:01:00Z"},
	}
	roundRows, _, err := readers.WorkerRounds(t.Context(), recordrelations.Request{Equal: map[string]any{"worker_id": "w-01"}})
	if err != nil || len(roundRows) != 2 {
		t.Fatalf("read worker_rounds: len=%d err=%v", len(roundRows), err)
	}
	if roundRows[0].ReplyTo != nil {
		t.Fatalf("non-reply message reply_to = %v, want nil", *roundRows[0].ReplyTo)
	}
	if roundRows[1].ReplyTo == nil || *roundRows[1].ReplyTo != "[4]" {
		t.Fatalf("singleton reply_to = %v, want \"[4]\"", roundRows[1].ReplyTo)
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

type stubOverlaySource struct {
	entries []OverlayPathEntry
}

func (s stubOverlaySource) OverlayPaths(_ context.Context, _ string) ([]OverlayPathEntry, error) {
	return s.entries, nil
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
	}
	rRows, _, err := readers.WorkerReports(t.Context(), recordrelations.Request{})
	if err != nil || len(rRows) != 2 {
		t.Fatalf("WorkerReports = (%+v, err=%v), want 2 rows", rRows, err)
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

	// 3. OverlayPaths: entry with empty fields reports unreadable gap rather than
	// disappearing silently.
	oReaders := &recordrelations.Readers{}
	Bind(oReaders, Deps{
		SessionID: "sess-1",
		Overlays: stubOverlaySource{entries: []OverlayPathEntry{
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
