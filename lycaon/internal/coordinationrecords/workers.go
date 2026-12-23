package coordinationrecords

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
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

func (d Deps) readWorkers(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkersRow, error) {
	if d.IsWorker && strings.TrimSpace(d.WorkerID) == "" {
		return nil, nil
	}
	sessionID := d.effectiveRootSession()
	boardWorkers, err := d.Workers.BoardWorkers(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	recs, err := d.Workers.WorkerRecords(ctx, sessionID)
	if err != nil {
		return nil, err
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
	return out, nil
}

// readWorkerRounds reads round messages without accounting for any pending result.
func (d Deps) readWorkerRounds(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerRoundsRow, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil
	}
	sessionID := d.effectiveRootSession()
	recs, err := d.Workers.WorkerRecords(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	filterID, _ := req.Equal["worker_id"].(string)
	var out []recordrelations.WorkerRoundsRow
	for _, w := range recs {
		if filterID != "" && w.ID != filterID {
			continue
		}
		if d.IsWorker && w.ID != workerID {
			continue
		}
		rounds, msgs, err := d.Workers.WorkerRounds(ctx, w.ID)
		if err != nil {
			return nil, err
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
	return out, nil
}

func (d Deps) readWorkerReports(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerReportsRow, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil
	}
	tasks, err := d.Workers.WorkerTasks(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterTaskID, _ := req.Equal["task_id"].(string)
	var out []recordrelations.WorkerReportsRow
	for _, task := range tasks {
		if filterTaskID != "" && task.ID != filterTaskID {
			continue
		}
		if d.IsWorker && strings.TrimSpace(task.WorkerRecordID) != workerID {
			continue
		}
		if task.Result == nil && task.Failure == nil && task.Error == "" {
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
		row.RowUntrusted = row.Brief != nil || row.SuggestedNextTask != nil ||
			row.ObjectivesMet != nil || row.RemainingRisk != nil ||
			row.Findings != nil || row.CoverageGaps != nil || row.Error != nil
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskId < out[j].TaskId })
	return out, nil
}

func (d Deps) readWorkerPaths(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerPathsRow, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil
	}
	tasks, err := d.Workers.WorkerTasks(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	boardWorkers, err := d.Workers.BoardWorkers(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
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
	add := func(taskID, taskRootID, kind string, paths []string) {
		for _, raw := range paths {
			rootID, rel := resolveWorkerPathRoot(raw, taskRootID, d.Roots)
			if rel == "" {
				continue
			}
			if d.VisibleRoots != nil && (rootID == "" || !d.VisibleRoots[rootID]) {
				continue
			}
			k := key{taskID, rootID, rel, kind}
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, recordrelations.WorkerPathsRow{
				TaskId:       taskID,
				RootId:       rootID,
				Path:         rel,
				Kind:         kind,
				RowUntrusted: true,
			})
		}
	}
	for _, task := range tasks {
		if filterTaskID != "" && task.ID != filterTaskID {
			continue
		}
		if d.IsWorker && strings.TrimSpace(task.WorkerRecordID) != workerID {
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
	sort.Slice(out, func(i, j int) bool {
		if out[i].TaskId != out[j].TaskId {
			return out[i].TaskId < out[j].TaskId
		}
		if out[i].RootId != out[j].RootId {
			return out[i].RootId < out[j].RootId
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}

// resolveWorkerPathRoot binds one worker path to its actual containing root
// rather than stamping a blanket task root across multi-root entries.
func resolveWorkerPathRoot(raw, taskRootID string, roots []projectroot.RootRef) (rootID, rel string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "\x00") {
		return "", ""
	}
	if filepath.IsAbs(raw) {
		if len(roots) == 0 {
			return "", ""
		}
		root, matchedRel, ok := projectroot.MatchRoot(roots, raw)
		if !ok || strings.TrimSpace(root.ID) == "" || matchedRel == "" || matchedRel == "." || sandbox.HasParentTraversal(matchedRel) {
			return "", ""
		}
		for _, other := range roots {
			if other.ID == root.ID {
				continue
			}
			if otherRoot, otherRel, ok := projectroot.MatchRoot([]projectroot.RootRef{other}, raw); ok && otherRoot.ID != root.ID && len(otherRel) == len(matchedRel) {
				return "", ""
			}
		}
		return root.ID, matchedRel
	}
	slash := filepath.ToSlash(raw)
	if strings.HasPrefix(slash, "@") {
		root, parsedRel, ok := projectroot.ParseBaselinePath(roots, raw)
		if !ok || strings.TrimSpace(root.ID) == "" || parsedRel == "" || parsedRel == "." || sandbox.HasParentTraversal(parsedRel) {
			return "", ""
		}
		return root.ID, parsedRel
	}
	clean := filepath.ToSlash(filepath.Clean(slash))
	if clean == "" || clean == "." || filepath.IsAbs(clean) || sandbox.HasParentTraversal(clean) {
		return "", ""
	}
	taskRootID = strings.TrimSpace(taskRootID)
	if len(roots) > 0 {
		if taskRootID == "" {
			return "", ""
		}
		if _, ok := projectroot.RootRefByID(roots, taskRootID); !ok {
			return "", ""
		}
	}
	return taskRootID, clean
}

func (d Deps) readPathReservations(ctx context.Context, req recordrelations.Request) ([]recordrelations.PathReservationsRow, error) {
	entries, err := d.Workers.Reservations(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterTaskID, _ := req.Equal["task_id"].(string)
	out := make([]recordrelations.PathReservationsRow, 0, len(entries))
	for _, e := range entries {
		if filterTaskID != "" && e.JobID != filterTaskID {
			continue
		}
		out = append(out, recordrelations.PathReservationsRow{
			Path:         e.Path,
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
	return out, nil
}
