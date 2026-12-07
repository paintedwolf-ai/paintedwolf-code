package board

import (
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

type boardToolForensicWorkers struct {
	Notice string                  `json:"notice"`
	Tasks  []boardToolForensicTask `json:"tasks"`
}

type boardToolForensicTask struct {
	api.WorkerTask
	Scope               *boardToolForensicScope  `json:"scope,omitempty"`
	Files               []string                 `json:"files,omitempty"`
	FilesOmitted        int                      `json:"files_omitted,omitempty"`
	Result              *boardToolForensicResult `json:"result,omitempty"`
	TouchedPaths        []string                 `json:"touched_paths,omitempty"`
	TouchedPathsOmitted int                      `json:"touched_paths_omitted,omitempty"`
}

type boardToolForensicScope struct {
	Mode          api.TaskScopeMode `json:"mode"`
	BaseOverlayID string            `json:"base_overlay_id,omitempty"`
	Paths         []string          `json:"paths,omitempty"`
	PathsOmitted  int               `json:"paths_omitted,omitempty"`
}

type boardToolForensicResult struct {
	api.WorkerResult
	CompletionReport *boardToolForensicCompletionReport `json:"completion_report,omitempty"`
	ChangeReport     *boardToolForensicChangeReport     `json:"change_report,omitempty"`
}

type boardToolForensicCompletionReport struct {
	api.WorkerCompletionReport
	FilesModified        []string `json:"files_modified,omitempty"`
	FilesModifiedOmitted int      `json:"files_modified_omitted,omitempty"`
}

type boardToolForensicChangeReport struct {
	Changed         *workercompletion.ChangedPathSummary `json:"changed,omitempty"`
	WorkspaceDirty  bool                                 `json:"workspace_dirty,omitempty"`
	MutationTools   []string                             `json:"mutation_tools,omitempty"`
	SurveyTools     []string                             `json:"survey_tools,omitempty"`
	ReceiptCount    int                                  `json:"receipt_count,omitempty"`
	DiffStat        []api.WorkerDiffStat                 `json:"diff_stat,omitempty"`
	DiffStatOmitted int                                  `json:"diff_stat_omitted,omitempty"`
}

func buildBoardToolForensicWorkers(in *api.BoardForensicWorkers, lookup ChangedSummaryLookup) *boardToolForensicWorkers {
	if in == nil {
		return nil
	}
	tasks := make([]boardToolForensicTask, 0, len(in.Tasks))
	for _, task := range in.Tasks {
		base := task
		base.Scope = nil
		base.Files = nil
		base.Result = nil
		base.TouchedPaths = nil

		files, filesOmitted := boundBoardPathList(task.Files)
		touched, touchedOmitted := boundBoardPathList(task.TouchedPaths)

		var scope *boardToolForensicScope
		if task.Scope != nil {
			paths, omitted := boundBoardPathList(task.Scope.Paths)
			scope = &boardToolForensicScope{
				Mode:          task.Scope.Mode,
				BaseOverlayID: task.Scope.BaseOverlayID,
				Paths:         paths,
				PathsOmitted:  omitted,
			}
		}

		var result *boardToolForensicResult
		if task.Result != nil {
			resBase := *task.Result
			resBase.CompletionReport = nil
			resBase.ChangeReport = nil

			var comp *boardToolForensicCompletionReport
			if task.Result.CompletionReport != nil {
				compBase := *task.Result.CompletionReport
				compBase.FilesModified = nil
				fm, fmOmitted := workercompletion.BoundReportFilesModified(task.Result.CompletionReport.FilesModified, 0)
				comp = &boardToolForensicCompletionReport{
					WorkerCompletionReport: compBase,
					FilesModified:          fm,
					FilesModifiedOmitted:   fmOmitted,
				}
			}

			var chg *boardToolForensicChangeReport
			if task.Result.ChangeReport != nil {
				cr := task.Result.ChangeReport
				var summary *workercompletion.ChangedPathSummary
				if lookup != nil && task.ID != "" {
					if s, ok := lookup(task.ID); ok && s != nil && !s.Empty() {
						summary = s.Clone()
					}
				}
				if summary == nil && len(cr.ChangedPaths) > 0 {
					var suggested []string
					if task.Scope != nil && len(task.Scope.Paths) > 0 {
						suggested = task.Scope.Paths
					} else {
						suggested = task.Files
					}
					s := workercompletion.SummarizeChangedEntries(workercompletion.ChangedEntriesFromPaths(cr.ChangedPaths), suggested)
					if !s.Empty() {
						summary = &s
					}
				}
				diffStat, diffStatOmitted := boundDiffStat(cr.DiffStat)
				chg = &boardToolForensicChangeReport{
					Changed:         summary,
					WorkspaceDirty:  cr.WorkspaceDirty,
					MutationTools:   append([]string(nil), cr.MutationTools...),
					SurveyTools:     append([]string(nil), cr.SurveyTools...),
					ReceiptCount:    cr.ReceiptCount,
					DiffStat:        diffStat,
					DiffStatOmitted: diffStatOmitted,
				}
			}

			result = &boardToolForensicResult{
				WorkerResult:     resBase,
				CompletionReport: comp,
				ChangeReport:     chg,
			}
		}

		tasks = append(tasks, boardToolForensicTask{
			WorkerTask:          base,
			Scope:               scope,
			Files:               files,
			FilesOmitted:        filesOmitted,
			Result:              result,
			TouchedPaths:        touched,
			TouchedPathsOmitted: touchedOmitted,
		})
	}
	return &boardToolForensicWorkers{
		Notice: in.Notice,
		Tasks:  tasks,
	}
}

func boundDiffStat(stats []api.WorkerDiffStat) ([]api.WorkerDiffStat, int) {
	if len(stats) == 0 {
		return nil, 0
	}
	kept := make([]api.WorkerDiffStat, 0, min(len(stats), workercompletion.MaxChangedPathSample))
	curBytes := 2 // "[]"
	for _, st := range stats {
		if len(kept) >= workercompletion.MaxChangedPathSample {
			break
		}
		if curBytes+len(st.Path)-16 > workercompletion.MaxChangedPathSummaryBytes {
			continue
		}
		cand := slices.Concat(kept, []api.WorkerDiffStat{st})
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > workercompletion.MaxChangedPathSummaryBytes {
			continue
		}
		kept = cand
		curBytes = len(raw)
	}
	omitted := len(stats) - len(kept)
	if len(kept) == 0 {
		return nil, omitted
	}
	return kept, omitted
}
