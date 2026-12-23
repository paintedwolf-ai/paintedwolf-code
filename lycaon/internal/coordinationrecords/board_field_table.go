package coordinationrecords

import "github.com/lycaon/lycaon/pkg/api"

// BoardFieldHome maps one pack_board result field at its detail levels to the
// record relation and column that project it, or the typed reason it is not
// needed as a stored column.
type BoardFieldHome struct {
	Section   string
	Field     string
	Levels    []api.BoardDetailLevel
	Relation  string
	Column    string
	NotNeeded string
	DerivedBy string
}

var (
	allBoardLevels    = []api.BoardDetailLevel{api.BoardDetailLevelStatus, api.BoardDetailLevelCompact, api.BoardDetailLevelFull, api.BoardDetailLevelForensic}
	workerBoardLevels = []api.BoardDetailLevel{api.BoardDetailLevelCompact, api.BoardDetailLevelFull, api.BoardDetailLevelForensic}
	forensicOnly      = []api.BoardDetailLevel{api.BoardDetailLevelForensic}
)

// packBoardFieldTable is the typed mapping of every field returned by
// pack_board across status, compact, full, and forensic detail levels.
var packBoardFieldTable = []BoardFieldHome{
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
	{Section: "repo", Field: "repo.incomplete", Levels: allBoardLevels, Relation: "coverage", Column: "complete"},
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
	{Section: "workers", Field: "workers.replies_waiting", Levels: workerBoardLevels, Relation: "workers", Column: "replies_waiting"},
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
	{Section: "forensic", Field: "forensic_workers.tasks.change_report.diff_stat", Levels: forensicOnly, Relation: "overlay_paths", Column: "added"},
	{Section: "forensic", Field: "forensic_workers.tasks.failure", Levels: forensicOnly, Relation: "worker_reports", Column: "failure"},
	{Section: "forensic", Field: "forensic_workers.tasks.error", Levels: forensicOnly, Relation: "worker_reports", Column: "error"},
	{Section: "forensic", Field: "forensic_workers.tasks.touched_paths", Levels: forensicOnly, Relation: "worker_paths", Column: "path"},
	{Section: "forensic", Field: "forensic_workers.tasks.scope.paths", Levels: forensicOnly, Relation: "worker_paths", Column: "path"},
	{Section: "forensic", Field: "forensic_workers.tasks.files", Levels: forensicOnly, Relation: "worker_paths", Column: "path"},
}
