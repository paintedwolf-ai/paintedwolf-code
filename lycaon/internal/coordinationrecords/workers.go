package coordinationrecords

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (d Deps) readWorkers(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkersRow, []recordrelations.Incomplete, error) {
	if d.IsWorker && strings.TrimSpace(d.WorkerID) == "" {
		return nil, nil, nil
	}
	sessionID := d.effectiveRootSession()
	boardWorkers, err := d.Workers.BoardWorkers(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	recs, err := d.Workers.WorkerRecords(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	tasks, err := d.Workers.WorkerTasks(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	taskByID := make(map[string]api.WorkerTask, len(tasks))
	for _, task := range tasks {
		taskByID[task.ID] = task
	}
	recByID := make(map[string]workerrecords.Worker, len(recs))
	recByChild := make(map[string]workerrecords.Worker, len(recs))
	for _, rec := range recs {
		recByID[rec.ID] = rec
		if rec.ChildSessionID != "" {
			recByChild[rec.ChildSessionID] = rec
		}
	}
	filterID, _ := req.Equal["worker_id"].(string)
	out := make([]recordrelations.WorkersRow, 0, len(boardWorkers))
	unreadable := false
	excludedByID := false
	for _, bw := range boardWorkers {
		wid := strings.TrimSpace(bw.WorkerID)
		if wid == "" && bw.ChildSessionID != "" {
			wid = strings.TrimSpace(recByChild[bw.ChildSessionID].ID)
		}
		if wid == "" {
			// Stable worker_id is required; never substitute display Name, and report the gap.
			unreadable = true
			continue
		}
		if filterID != "" && wid != filterID {
			continue
		}
		if d.IsWorker && wid != d.WorkerID {
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.Workers, req, wid, bw.LatestJobID, bw.ChildSessionID) {
				excludedByID = true
			}
			continue
		}
		rec := recByID[wid]
		unread := int64(bw.UnreadMessageCount)
		if d.IsWorker {
			// The board counts the coordinator's unread messages.
			if unread, err = d.unreadForReader(ctx, wid); err != nil {
				return nil, nil, err
			}
		}
		role := "worker"
		if strings.TrimSpace(bw.AgentType) != "" {
			role = strings.TrimSpace(bw.AgentType)
		}
		var endedAt *string
		if bw.State == api.WorkerStateClosed {
			endedAt = strPtr(rec.ClosedAt)
		}
		about := strings.TrimSpace(bw.About)
		if about == "" {
			about = strings.TrimSpace(rec.Charter.Goal)
		}
		var attentionRank *int64
		if rank, ok := workerroster.AttentionRank(workerstate.State(strings.TrimSpace(string(bw.State)))); ok {
			attentionRank = int64Ptr(int64(rank))
		}
		row := recordrelations.WorkersRow{
			WorkerId:       wid,
			Name:           bw.Name,
			AgentType:      strPtr(bw.AgentType),
			Role:           role,
			State:          bw.State,
			Reason:         strPtr(string(bw.Reason)),
			WorkspaceState: strPtr(bw.WorkspaceState),
			About:          strPtr(about),
			ParkedReason:   strPtr(bw.ParkedReason),
			ParkedUntil:    strPtr(bw.ParkedUntilAt),
			LatestTaskId:   strPtr(bw.LatestJobID),
			ChildSessionId: strPtr(bw.ChildSessionID),
			BlueprintPath:  strPtr(strings.TrimSpace(rec.BlueprintPath)),
			UnreadMessages: unread,
			RepliesWaiting: int64(bw.RepliesWaiting),
			ResultsAhead:   rec.ResultsAhead,
			AttentionRank:  attentionRank,
			StartedAt:      strPtr(rec.CreatedAt),
			UpdatedAt:      strPtr(bw.UpdatedAt),
			EndedAt:        endedAt,
			// An assignment is in the words of the session that reads it, unless it
			// was copied. The reason for a wait is the worker's.
			RowUntrusted: rec.TextCopied || bw.ParkedReason != "",
		}
		latest, found := taskByID[bw.LatestJobID]
		if bw.LatestJobID != "" && !found || bw.LatestJobID == "" && rec.NextRoundOrdinal > 1 {
			return nil, nil, fmt.Errorf("worker %s has no job for its last round", wid)
		}
		workerAssignment(&row, rec, latest, taskByID)
		if latest.ID != "" {
			stop, err := d.Workers.JobStop(ctx, latest.ID)
			if err != nil {
				return nil, nil, err
			}
			if stop != nil {
				row.Stop, row.StopReason = strPtr("requested"), strPtr(stop.Reason)
			}
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerId < out[j].WorkerId })
	gaps := append(recordrelations.WithheldWorkerRecord(recordrelations.Workers, req, excludedByID), d.gap(recordrelations.ReasonUnreadable, unreadable)...)
	return out, gaps, nil
}

// workerAssignment fills the columns a worker is started and stopped by. latest
// is its latest round's job, empty for a worker that has none.
func workerAssignment(row *recordrelations.WorkersRow, rec workerrecords.Worker, latest api.WorkerTask, tasks map[string]api.WorkerTask) {
	brief := rec.Charter
	row.SharedContext, brief.SharedContext = strPtr(brief.SharedContext), ""
	if brief.Goal != "" {
		row.Brief = jsonPtr(brief)
	}
	row.WorkflowWorkId = strPtr(rec.WorkflowWorkID)
	if latest.ID == "" {
		row.Scope = jsonPtr(api.TaskScope{Mode: api.TaskScopeMode(rec.ScopeMode)})
		row.Files = jsonPtr(rec.Files)
		return
	}
	row.Scope = jsonPtr(latest.EffectiveScope())
	row.Files = jsonPtr(append([]string{}, latest.Files...))
	var after []string
	for _, id := range latest.AfterWorkers {
		if name := tasks[id].WorkerName; name != "" {
			after = append(after, name)
		}
	}
	if len(after) > 0 {
		row.AfterWorkers = jsonPtr(after)
	}
	row.ReviewOf = strPtr(latest.ReviewOf)
	row.Outcome = strPtr("started")
	if row.State == api.WorkerStateWaiting {
		row.Outcome = strPtr("queued")
	}
	if rec.NextRoundOrdinal > 1 {
		row.Round = int64Ptr(rec.NextRoundOrdinal - 1)
	}
}

// readerRole is the side of a worker's messages this invocation reads as.
func (d Deps) readerRole() workerrecords.Role {
	if d.IsWorker {
		return workerrecords.RoleWorker
	}
	return workerrecords.RoleCoordinator
}

// unreadBy reports whether m is outstanding for this invocation's reader.
func (d Deps) unreadBy(m workerrecords.Message, state workerrecords.MessageState) bool {
	return m.RecipientRole == d.readerRole() && state.Read == workerrecords.ReadStateUnread
}

func (d Deps) unreadForReader(ctx context.Context, workerID string) (int64, error) {
	_, msgs, err := d.roundHistory(ctx, workerID)
	if err != nil {
		return 0, err
	}
	states, err := d.Workers.MessageStates(ctx, workerID)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, m := range msgs {
		n += boolInt64(d.unreadBy(m, states[m.Seq]))
	}
	return n, nil
}

func (d Deps) readWorkerReports(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerReportsRow, []recordrelations.Incomplete, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil, nil
	}
	tasks, err := d.Workers.WorkerTasks(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterTaskID, _ := req.Equal["task_id"].(string)
	var out []recordrelations.WorkerReportsRow
	excludedByID := false
	for _, task := range tasks {
		if filterTaskID != "" && task.ID != filterTaskID {
			continue
		}
		if task.Result == nil && task.Failure == nil && task.Error == "" {
			continue
		}
		if d.IsWorker && strings.TrimSpace(task.WorkerRecordID) != workerID {
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerReports, req, task.ID) {
				excludedByID = true
			}
			continue
		}
		row := recordrelations.WorkerReportsRow{
			TaskId:    task.ID,
			LegStatus: api.WorkerTaskLegStatus(task),
			Failure:   jsonPtr(task.Failure),
			Error:     strPtr(task.Error),
		}
		if task.Result != nil {
			row.ReportEvaluated = boolInt64(task.Result.ReportEvaluated)
			row.HintCode = strPtr(task.Result.HintCode)
			row.Grounding = jsonPtr(task.Result.Grounding)
			row.PolicyFeedback = jsonPtr(task.Result.PolicyFeedback)
			if cr := task.Result.CompletionReport; cr != nil {
				row.DeclaredLegStatus = strPtr(cr.DeclaredLegStatus)
				row.Brief = strPtr(cr.Brief)
				row.SuggestedNextTask = strPtr(cr.SuggestedNextTask)
				row.ObjectivesMet = jsonPtr(cr.ObjectivesMet)
				row.RemainingRisk = jsonPtr(cr.RemainingRisk)
				row.Findings = jsonPtr(cr.Findings)
				row.FindingDispositions = jsonPtr(cr.FindingDispositions)
				row.CoverageGaps = jsonPtr(cr.CoverageGaps)
				row.CoverageReview = jsonPtr(cr.CoverageReview)
				row.CitedUrls = jsonPtr(cr.CitedURLs)
				row.CitedResults = jsonPtr(cr.CitedResults)
				row.EvidenceObligations = jsonPtr(cr.EvidenceObligations)
				row.Verification = jsonPtr(cr.Verification)
			}
			if ch := task.Result.ChangeReport; ch != nil {
				row.WorkspaceDirty = boolInt64Ptr(ch.WorkspaceDirty)
				row.MutationTools = jsonPtr(ch.MutationTools)
				row.SurveyTools = jsonPtr(ch.SurveyTools)
				row.ReceiptCount = int64Ptr(int64(ch.ReceiptCount))
			}
		}
		row.RowUntrusted = workerReportHasUntrustedText(row)
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskId < out[j].TaskId })
	return out, recordrelations.WithheldWorkerRecord(recordrelations.WorkerReports, req, excludedByID), nil
}

func workerReportHasUntrustedText(row recordrelations.WorkerReportsRow) bool {
	return row.Brief != nil ||
		row.SuggestedNextTask != nil ||
		row.ObjectivesMet != nil ||
		row.RemainingRisk != nil ||
		row.Findings != nil ||
		row.FindingDispositions != nil ||
		row.CoverageGaps != nil ||
		row.CoverageReview != nil ||
		row.CitedUrls != nil ||
		row.CitedResults != nil ||
		row.EvidenceObligations != nil ||
		row.Verification != nil ||
		row.Failure != nil ||
		row.Error != nil
}

func (d Deps) readWorkerPaths(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerPathsRow, []recordrelations.Incomplete, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil, nil
	}
	tasks, err := d.Workers.WorkerTasks(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterTaskID, _ := req.Equal["task_id"].(string)
	type key struct{ taskID, rootID, path, kind string }
	seen := map[key]bool{}
	var out []recordrelations.WorkerPathsRow
	var gaps []recordrelations.Incomplete
	hidden := false
	addRow := func(taskID, rootID, rel, kind string) {
		k := key{taskID, rootID, rel, kind}
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, recordrelations.WorkerPathsRow{
			TaskId:       taskID,
			RootId:       strPtr(rootID),
			Path:         rel,
			Kind:         kind,
			RowUntrusted: true,
		})
	}
	add := func(taskID, taskRootID, kind string, paths []string) {
		for _, raw := range paths {
			if raw == "" {
				continue
			}
			rootID, rel := projectroot.BindWorkerPath(d.Roots, taskRootID, raw)
			inReach := d.VisibleRoots == nil || projectroot.WorkerPathInReach(d.Roots, d.VisibleRoots, taskRootID, raw)
			if !inReach {
				hidden = true
				continue
			}
			if rel == "" {
				rel = raw
			}
			addRow(taskID, rootID, rel, kind)
		}
	}
	excludedByID := false
	for _, task := range tasks {
		if filterTaskID != "" && task.ID != filterTaskID {
			continue
		}
		if d.IsWorker && strings.TrimSpace(task.WorkerRecordID) != workerID {
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerPaths, req, task.ID) {
				excludedByID = true
			}
			continue
		}
		rootID := strings.TrimSpace(task.WorkspaceRootID)
		if task.Scope != nil {
			add(task.ID, rootID, WorkerPathKindScope, task.Scope.Paths)
		}
		add(task.ID, rootID, WorkerPathKindFile, task.Files)
		touchedPaths, complete, err := d.Workers.WorkerTouchedPaths(ctx, task.ID)
		if err != nil {
			return nil, nil, err
		}
		if !complete {
			gaps = append(gaps, recordrelations.Incomplete{
				Reason:  recordrelations.ReasonNotRetained,
				Subject: task.ID,
				Count:   1,
			})
		}
		for _, path := range touchedPaths {
			_, attached := projectroot.RootRefByID(d.Roots, path.RootID)
			if path.RootID == "" || len(d.Roots) != 0 && !attached || d.VisibleRoots != nil && !d.VisibleRoots[path.RootID] {
				hidden = true
				continue
			}
			addRow(task.ID, path.RootID, path.Rel, WorkerPathKindTouched)
		}
		if task.Result != nil && task.Result.CompletionReport != nil {
			add(task.ID, rootID, WorkerPathKindReported, task.Result.CompletionReport.FilesModified)
		}
	}
	rootOf := func(row recordrelations.WorkerPathsRow) string {
		if row.RootId == nil {
			return ""
		}
		return *row.RootId
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TaskId != out[j].TaskId {
			return out[i].TaskId < out[j].TaskId
		}
		if rootOf(out[i]) != rootOf(out[j]) {
			return rootOf(out[i]) < rootOf(out[j])
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Kind < out[j].Kind
	})
	if withheld := recordrelations.WithheldWorkerRecord(recordrelations.WorkerPaths, req, excludedByID); len(withheld) > 0 {
		gaps = append(gaps, withheld...)
	} else if hidden {
		gaps = append(gaps, d.gap(recordrelations.ReasonWithheld, true)...)
	}
	return out, gaps, nil
}

func (d Deps) readPathReservations(ctx context.Context, req recordrelations.Request) ([]recordrelations.PathReservationsRow, []recordrelations.Incomplete, error) {
	entries, err := d.Workers.Reservations(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	tasks, err := d.Workers.WorkerTasks(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	taskRoots := make(map[string]string, len(tasks))
	for _, task := range tasks {
		taskRoots[task.ID] = task.WorkspaceRootID
	}
	hidden := false
	filterTaskID, _ := req.Equal["task_id"].(string)
	out := make([]recordrelations.PathReservationsRow, 0, len(entries))
	for _, e := range entries {
		if filterTaskID != "" && e.JobID != filterTaskID {
			continue
		}
		folder := taskRoots[e.JobID]
		if d.VisibleRoots != nil && !projectroot.WorkerPathInReach(d.Roots, d.VisibleRoots, folder, e.Path) {
			hidden = true
			continue
		}
		rootID, _ := projectroot.BindWorkerPath(d.Roots, folder, e.Path)
		out = append(out, recordrelations.PathReservationsRow{
			Path:         e.Path,
			RootId:       strPtr(rootID),
			TaskId:       e.JobID,
			LegLabel:     strPtr(e.LegLabel),
			RowUntrusted: true,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].TaskId < out[j].TaskId
	})
	return out, d.gap(recordrelations.ReasonWithheld, hidden), nil
}

// gap reports one gap of the chat's coordination records when there is one.
func (d Deps) gap(reason recordrelations.IncompleteReason, lacking bool) []recordrelations.Incomplete {
	if !lacking {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: reason, Subject: d.effectiveRootSession(), Count: 1}}
}
