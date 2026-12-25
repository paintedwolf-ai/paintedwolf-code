package coordinationrecords

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// AttentionRank maps a worker state onto the board's attention rank:
// 0 asking, 1 recovering, 2 failed, 3 delivered, 4 working, 5 waiting,
// 6 planned, 7 idle; nil when closed.
func AttentionRank(state string) *int64 {
	switch strings.TrimSpace(state) {
	case "asking":
		return int64Ptr(0)
	case "recovering":
		return int64Ptr(1)
	case "failed":
		return int64Ptr(2)
	case "delivered":
		return int64Ptr(3)
	case "working":
		return int64Ptr(4)
	case "waiting":
		return int64Ptr(5)
	case "planned":
		return int64Ptr(6)
	case "idle":
		return int64Ptr(7)
	case "closed":
		return nil
	default:
		return int64Ptr(7)
	}
}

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
	excludedByID := false
	for _, bw := range boardWorkers {
		wid := strings.TrimSpace(bw.WorkerID)
		if wid == "" && bw.ChildSessionID != "" {
			wid = strings.TrimSpace(recByChild[bw.ChildSessionID].ID)
		}
		if wid == "" {
			// Stable worker_id is required; never substitute display Name.
			continue
		}
		if filterID != "" && wid != filterID {
			continue
		}
		if d.IsWorker && wid != d.WorkerID {
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.Workers, req, map[string]string{
				"worker_id":        wid,
				"latest_task_id":   bw.LatestJobID,
				"child_session_id": bw.ChildSessionID,
			}) {
				excludedByID = true
			}
			continue
		}
		rec := recByID[wid]
		role := "worker"
		if strings.TrimSpace(bw.AgentType) != "" {
			role = strings.TrimSpace(bw.AgentType)
		}
		startedAt := rec.CreatedAt
		if startedAt == "" {
			startedAt = bw.UpdatedAt
		}
		updatedAt := bw.UpdatedAt
		if updatedAt == "" {
			updatedAt = startedAt
		}
		var endedAt *string
		if bw.State == api.WorkerStateClosed {
			if rec.ClosedAt != "" {
				endedAt = strPtr(rec.ClosedAt)
			} else if updatedAt != "" {
				endedAt = strPtr(updatedAt)
			}
		}
		about := strings.TrimSpace(bw.About)
		if about == "" {
			about = strings.TrimSpace(rec.Charter.Goal)
		}
		row := recordrelations.WorkersRow{
			WorkerId:       wid,
			Name:           bw.Name,
			AgentType:      strPtr(bw.AgentType),
			Role:           role,
			State:          string(bw.State),
			Reason:         strPtr(string(bw.Reason)),
			WorkspaceState: strPtr(string(bw.WorkspaceState)),
			About:          strPtr(about),
			ParkedReason:   strPtr(bw.ParkedReason),
			ParkedUntil:    strPtr(bw.ParkedUntilAt),
			LatestTaskId:   strPtr(bw.LatestJobID),
			ChildSessionId: strPtr(bw.ChildSessionID),
			BlueprintPath:  strPtr(strings.TrimSpace(rec.BlueprintPath)),
			UnreadMessages: int64(bw.UnreadMessageCount),
			AttentionRank:  AttentionRank(string(bw.State)),
			StartedAt:      startedAt,
			UpdatedAt:      updatedAt,
			EndedAt:        endedAt,
			RowUntrusted:   about != "" || bw.ParkedReason != "",
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerId < out[j].WorkerId })
	return out, recordrelations.WithheldWorkerRecord(recordrelations.Workers, req, excludedByID), nil
}

// readWorkerRounds reads round messages without accounting for any pending result.
func (d Deps) readWorkerRounds(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil, nil
	}
	sessionID := d.effectiveRootSession()
	recs, err := d.Workers.WorkerRecords(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	filterID, _ := req.Equal["worker_id"].(string)
	filterOverlay, _ := req.Equal["overlay_id"].(string)
	filterResult, _ := req.Equal["result_handle"].(string)
	var out []recordrelations.WorkerRoundsRow
	excludedByID := false
	for _, w := range recs {
		if filterID != "" && w.ID != filterID {
			continue
		}
		if d.IsWorker && w.ID != workerID {
			if filterOverlay == "" && filterResult == "" {
				if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerRounds, req, map[string]string{"worker_id": w.ID}) {
					excludedByID = true
				}
				continue
			}
			rounds, _, err := d.Workers.WorkerRounds(ctx, w.ID)
			if err != nil {
				return nil, nil, err
			}
			for _, r := range rounds {
				if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerRounds, req, map[string]string{
					"worker_id":     w.ID,
					"overlay_id":    r.ResultID,
					"result_handle": r.ResultID,
				}) {
					excludedByID = true
					break
				}
			}
			continue
		}
		rounds, msgs, err := d.Workers.WorkerRounds(ctx, w.ID)
		if err != nil {
			return nil, nil, err
		}
		roundByOrd := make(map[int64]workerrecords.Round, len(rounds))
		for _, r := range rounds {
			roundByOrd[r.Ordinal] = r
		}
		for _, m := range msgs {
			r := roundByOrd[m.RoundOrdinal]
			var replyTo *string
			if m.ReplyToSeq > 0 {
				replyTo = strPtr(fmt.Sprintf("[%d]", m.ReplyToSeq))
			}
			out = append(out, recordrelations.WorkerRoundsRow{
				WorkerId:     w.ID,
				Round:        m.RoundOrdinal,
				Seq:          m.Seq,
				AgentType:    strPtr(w.AgentType),
				ScopeMode:    strPtr(w.ScopeMode),
				FromActor:    string(m.SenderRole),
				Text:         strPtr(m.Body),
				Settled:      boolInt64(r.SettledAt != ""),
				Changed:      boolInt64(r.CheckpointID != ""),
				OverlayId:    strPtr(r.ResultID),
				NeedsReply:   boolInt64(m.NeedsReply),
				ReplyTo:      replyTo,
				ResultHandle: strPtr(r.ResultID),
				CreatedAt:    m.CreatedAt,
				RowUntrusted: m.Body != "",
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WorkerId != out[j].WorkerId {
			return out[i].WorkerId < out[j].WorkerId
		}
		if out[i].Round != out[j].Round {
			return out[i].Round < out[j].Round
		}
		return out[i].Seq < out[j].Seq
	})
	return out, recordrelations.WithheldWorkerRecord(recordrelations.WorkerRounds, req, excludedByID), nil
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
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerReports, req, map[string]string{"task_id": task.ID}) {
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
			row.HintCode = strPtr(task.Result.HintCode)
			row.Grounding = jsonPtr(task.Result.Grounding)
			row.PolicyFeedback = jsonPtr(task.Result.PolicyFeedback)
			if cr := task.Result.CompletionReport; cr != nil {
				row.ReportEvaluated = 1
				if cr.LegStatus != "" {
					row.LegStatus = string(cr.LegStatus)
				}
				row.DeclaredLegStatus = strPtr(string(cr.DeclaredLegStatus))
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
		row.RowUntrusted = row.ReportEvaluated != 0 || row.Failure != nil || row.Error != nil
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskId < out[j].TaskId })
	return out, recordrelations.WithheldWorkerRecord(recordrelations.WorkerReports, req, excludedByID), nil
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
	boardWorkers, err := d.Workers.BoardWorkers(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	readPathsByJob := make(map[string][]string, len(boardWorkers))
	for _, bw := range boardWorkers {
		if bw.LatestJobID != "" && len(bw.ReadPaths) > 0 {
			readPathsByJob[bw.LatestJobID] = bw.ReadPaths
		}
	}
	filterTaskID, _ := req.Equal["task_id"].(string)
	type key struct{ taskID, rootID, path, kind string }
	seen := map[key]bool{}
	var out []recordrelations.WorkerPathsRow
	hidden := false
	add := func(taskID, taskRootID, kind string, paths []string) {
		for _, raw := range paths {
			rootID, rel := projectroot.BindWorkerPath(d.Roots, taskRootID, raw)
			if rel == "" {
				continue
			}
			if d.VisibleRoots != nil && !projectroot.WorkerPathInReach(d.Roots, d.VisibleRoots, taskRootID, raw) {
				hidden = true
				continue
			}
			k := key{taskID, rootID, rel, kind}
			if seen[k] {
				continue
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
	}
	excludedByID := false
	for _, task := range tasks {
		if filterTaskID != "" && task.ID != filterTaskID {
			continue
		}
		if d.IsWorker && strings.TrimSpace(task.WorkerRecordID) != workerID {
			if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerPaths, req, map[string]string{"task_id": task.ID}) {
				excludedByID = true
			}
			continue
		}
		rootID := strings.TrimSpace(task.WorkspaceRootID)
		if task.Scope != nil {
			add(task.ID, rootID, "scope", task.Scope.Paths)
		}
		add(task.ID, rootID, "file", task.Files)
		add(task.ID, rootID, "read", readPathsByJob[task.ID])
		add(task.ID, rootID, "touched", task.TouchedPaths)
		if task.Result != nil && task.Result.CompletionReport != nil {
			add(task.ID, rootID, "reported", task.Result.CompletionReport.FilesModified)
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
	if gaps := recordrelations.WithheldWorkerRecord(recordrelations.WorkerPaths, req, excludedByID); len(gaps) > 0 {
		return out, gaps, nil
	}
	return out, d.gap(recordrelations.ReasonWithheld, hidden), nil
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
