package board

import (
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChangedSummaryLookup returns the stored changed-path summary for a worker job.
type ChangedSummaryLookup func(jobID string) (*workercompletion.ChangedPathSummary, bool)

// boardToolView is the model-facing JSON projection of api.BoardView for the
// pack_board tool. It replaces full changed_paths arrays on workers and merge
// plan entries with bounded ChangedPathSummary objects and bounds auxiliary path
// lists while leaving wire types unchanged for Den.
type boardToolView struct {
	SessionID         string                     `json:"session_id,omitempty"`
	Summary           string                     `json:"summary"`
	Repo              api.RepoBrief              `json:"repo"`
	Git               *api.BoardGitSlice         `json:"git,omitempty"`
	Scans             *api.BoardScansSlice       `json:"scans,omitempty"`
	Workers           []boardToolWorker          `json:"workers,omitempty"`
	WorkersNextCursor string                     `json:"workers_next_cursor,omitempty"`
	WorkersHasMore    bool                       `json:"workers_has_more,omitempty"`
	WorkersOmitted    int                        `json:"workers_omitted,omitempty"`
	OverlayMergePlan  *boardToolOverlayMergePlan `json:"overlay_merge_plan,omitempty"`
	ActiveWorkflowRun *api.WorkflowRun           `json:"active_workflow_run,omitempty"`
	ForensicWorkers   *boardToolForensicWorkers  `json:"forensic_workers,omitempty"`
	Cost              *api.CostSummary           `json:"cost"`
	PackContentHash   string                     `json:"pack_content_hash"`
	DetailLevel       api.BoardDetailLevel       `json:"detail_level"`
	Board             string                     `json:"board"`
	BoardChars        int                        `json:"board_chars"`
	Truncated         bool                       `json:"truncated"`
	TruncatedSections []string                   `json:"truncated_sections,omitempty"`
	GeneratedAt       string                     `json:"generated_at"`
	NowLine           string                     `json:"now_line"`
}

type boardToolWorker struct {
	WorkerID               string                               `json:"worker_id,omitempty"`
	Name                   string                               `json:"name"`
	AgentType              string                               `json:"agent_type"`
	ChildSessionID         string                               `json:"child_session_id,omitempty"`
	LatestJobID            string                               `json:"latest_job_id,omitempty"`
	Round                  int                                  `json:"round,omitempty"`
	ScopeMode              string                               `json:"scope_mode,omitempty"`
	WorkspaceState         string                               `json:"workspace_state,omitempty"`
	State                  api.WorkerState                      `json:"state"`
	Reason                 api.WorkerStateReason                `json:"reason,omitempty"`
	StateLabel             string                               `json:"state_label,omitempty"`
	About                  string                               `json:"about,omitempty"`
	Question               string                               `json:"question,omitempty"`
	ParkedReason           string                               `json:"parked_reason,omitempty"`
	ParkedUntilAt          string                               `json:"parked_until_at,omitempty"`
	ResultHandle           string                               `json:"result_handle,omitempty"`
	ResultDisposition      api.WorkerResultDisposition          `json:"result_disposition,omitempty"`
	ShelveReason           string                               `json:"shelve_reason,omitempty"`
	DispositionLabel       string                               `json:"disposition_label,omitempty"`
	WorkspaceLabel         string                               `json:"workspace_label,omitempty"`
	UnreadMessageCount     int                                  `json:"unread_message_count,omitempty"`
	RepliesWaiting         int                                  `json:"replies_waiting,omitempty"`
	MessageHistoryRevision int64                                `json:"message_history_revision,omitempty"`
	UpdatedAt              string                               `json:"updated_at,omitempty"`
	ReadPaths              []string                             `json:"read_paths,omitempty"`
	ReadOmitted            int                                  `json:"read_omitted,omitempty"`
	Changed                *workercompletion.ChangedPathSummary `json:"changed,omitempty"`
	Reservations           []string                             `json:"reservations,omitempty"`
}

type boardToolOverlayMergePlan struct {
	PendingCount       int                              `json:"pending_count"`
	PromoteSequence    []string                         `json:"promote_sequence,omitempty"`
	SharedPaths        []api.OverlayMergeSharedPath     `json:"shared_paths,omitempty"`
	SharedPathsOmitted int                              `json:"shared_paths_omitted,omitempty"`
	Entries            []boardToolOverlayMergePlanEntry `json:"entries,omitempty"`
}

type boardToolOverlayMergePlanEntry struct {
	OverlayID            string                               `json:"overlay_id"`
	Worker               string                               `json:"worker"`
	AgentType            string                               `json:"agent_type,omitempty"`
	Changed              *workercompletion.ChangedPathSummary `json:"changed,omitempty"`
	CleanPaths           []string                             `json:"clean_paths,omitempty"`
	CleanPathsOmitted    int                                  `json:"clean_paths_omitted,omitempty"`
	ConflictPaths        []string                             `json:"conflict_paths,omitempty"`
	ConflictPathsOmitted int                                  `json:"conflict_paths_omitted,omitempty"`
	PromoteOrder         api.WorkerPromoteOrderKind           `json:"promote_order,omitempty"`
	PromoteAfter         []string                             `json:"promote_after,omitempty"`
	BlockedBy            []string                             `json:"blocked_by,omitempty"`
	PreviewStale         bool                                 `json:"preview_stale,omitempty"`
}

func buildBoardToolView(view api.BoardView, lookup ChangedSummaryLookup) boardToolView {
	out := boardToolView{
		SessionID:         view.SessionID,
		Summary:           view.Summary,
		Repo:              view.Repo,
		Git:               view.Git,
		Scans:             view.Scans,
		WorkersNextCursor: view.WorkersNextCursor,
		WorkersHasMore:    view.WorkersHasMore,
		WorkersOmitted:    view.WorkersOmitted,
		ActiveWorkflowRun: view.ActiveWorkflowRun,
		ForensicWorkers:   buildBoardToolForensicWorkers(view.ForensicWorkers, lookup),
		Cost:              view.Cost,
		PackContentHash:   view.PackContentHash,
		DetailLevel:       view.DetailLevel,
		Board:             view.Board,
		BoardChars:        view.BoardChars,
		Truncated:         view.Truncated,
		TruncatedSections: view.TruncatedSections,
		GeneratedAt:       view.GeneratedAt,
		NowLine:           view.NowLine,
	}
	summaryByHandle := make(map[string]*workercompletion.ChangedPathSummary, len(view.Workers))
	if view.Workers != nil {
		out.Workers = make([]boardToolWorker, 0, len(view.Workers))
		for _, w := range view.Workers {
			summary := boardWorkerChangedSummary(w, lookup)
			if summary != nil && w.ResultHandle != "" {
				summaryByHandle[w.ResultHandle] = summary
			}
			out.Workers = append(out.Workers, boardToolWorker{
				WorkerID:               w.WorkerID,
				Name:                   w.Name,
				AgentType:              w.AgentType,
				ChildSessionID:         w.ChildSessionID,
				LatestJobID:            w.LatestJobID,
				Round:                  w.Round,
				ScopeMode:              w.ScopeMode,
				WorkspaceState:         w.WorkspaceState,
				State:                  w.State,
				Reason:                 w.Reason,
				StateLabel:             w.StateLabel,
				About:                  w.About,
				Question:               w.Question,
				ParkedReason:           w.ParkedReason,
				ParkedUntilAt:          w.ParkedUntilAt,
				ResultHandle:           w.ResultHandle,
				ResultDisposition:      w.ResultDisposition,
				ShelveReason:           w.ShelveReason,
				DispositionLabel:       w.DispositionLabel,
				WorkspaceLabel:         w.WorkspaceLabel,
				UnreadMessageCount:     w.UnreadMessageCount,
				RepliesWaiting:         w.RepliesWaiting,
				MessageHistoryRevision: w.MessageHistoryRevision,
				UpdatedAt:              w.UpdatedAt,
				ReadPaths:              w.ReadPaths,
				ReadOmitted:            w.ReadOmitted,
				Changed:                summary,
				Reservations:           w.Reservations,
			})
		}
	}
	if view.OverlayMergePlan != nil {
		shared, sharedOmitted := boundSharedPaths(view.OverlayMergePlan.SharedPaths)
		plan := &boardToolOverlayMergePlan{
			PendingCount:       view.OverlayMergePlan.PendingCount,
			PromoteSequence:    view.OverlayMergePlan.PromoteSequence,
			SharedPaths:        shared,
			SharedPathsOmitted: sharedOmitted,
		}
		if len(view.OverlayMergePlan.Entries) > 0 {
			plan.Entries = make([]boardToolOverlayMergePlanEntry, 0, len(view.OverlayMergePlan.Entries))
			for _, e := range view.OverlayMergePlan.Entries {
				var summary *workercompletion.ChangedPathSummary
				if e.OverlayID != "" {
					if s, ok := summaryByHandle[e.OverlayID]; ok && s != nil {
						summary = s.Clone()
					} else if lookup != nil {
						if s, ok := lookup(e.OverlayID); ok && s != nil && !s.Empty() {
							summary = s.Clone()
						}
					}
				}
				if summary == nil && len(e.ChangedPaths) > 0 {
					s := workercompletion.SummarizeChangedEntries(workercompletion.ChangedEntriesFromPaths(e.ChangedPaths), nil)
					if !s.Empty() {
						summary = &s
					}
				}
				clean, cleanOmitted := boundBoardPathList(e.CleanPaths)
				conflicts, conflictsOmitted := boundBoardPathList(e.ConflictPaths)
				plan.Entries = append(plan.Entries, boardToolOverlayMergePlanEntry{
					OverlayID:            e.OverlayID,
					Worker:               e.Worker,
					AgentType:            e.AgentType,
					Changed:              summary,
					CleanPaths:           clean,
					CleanPathsOmitted:    cleanOmitted,
					ConflictPaths:        conflicts,
					ConflictPathsOmitted: conflictsOmitted,
					PromoteOrder:         e.PromoteOrder,
					PromoteAfter:         e.PromoteAfter,
					BlockedBy:            e.BlockedBy,
					PreviewStale:         e.PreviewStale,
				})
			}
		}
		out.OverlayMergePlan = plan
	}
	return out
}

func boardWorkerChangedSummary(w api.BoardWorker, lookup ChangedSummaryLookup) *workercompletion.ChangedPathSummary {
	if lookup != nil && w.LatestJobID != "" {
		if s, ok := lookup(w.LatestJobID); ok && s != nil && !s.Empty() {
			return s.Clone()
		}
	}
	if len(w.ChangedPaths) == 0 && w.ChangedOmitted <= 0 {
		return nil
	}
	s := workercompletion.SummarizePartialChangedPaths(w.ChangedPaths, w.ChangedOmitted)
	if s.Empty() {
		return nil
	}
	return &s
}

func boundBoardPathList(paths []string) ([]string, int) {
	if len(paths) == 0 {
		return nil, 0
	}
	kept := make([]string, 0, min(len(paths), workercompletion.MaxChangedPathSample))
	curBytes := 2 // "[]"
	for _, p := range paths {
		if len(kept) >= workercompletion.MaxChangedPathSample {
			break
		}
		if curBytes+len(p)-16 > workercompletion.MaxChangedPathSummaryBytes {
			continue
		}
		cand := slices.Concat(kept, []string{p})
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > workercompletion.MaxChangedPathSummaryBytes {
			continue
		}
		kept = cand
		curBytes = len(raw)
	}
	omitted := len(paths) - len(kept)
	if len(kept) == 0 {
		return nil, omitted
	}
	return kept, omitted
}

func boundSharedPaths(rows []api.OverlayMergeSharedPath) ([]api.OverlayMergeSharedPath, int) {
	if len(rows) == 0 {
		return nil, 0
	}
	kept := make([]api.OverlayMergeSharedPath, 0, min(len(rows), workercompletion.MaxChangedPathSample))
	curBytes := 2 // "[]"
	for _, r := range rows {
		if len(kept) >= workercompletion.MaxChangedPathSample {
			break
		}
		if curBytes+len(r.Path)-16 > workercompletion.MaxChangedPathSummaryBytes {
			continue
		}
		cand := slices.Concat(kept, []api.OverlayMergeSharedPath{r})
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > workercompletion.MaxChangedPathSummaryBytes {
			continue
		}
		kept = cand
		curBytes = len(raw)
	}
	omitted := len(rows) - len(kept)
	if len(kept) == 0 {
		return nil, omitted
	}
	return kept, omitted
}
