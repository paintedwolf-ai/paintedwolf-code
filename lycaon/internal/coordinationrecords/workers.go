package coordinationrecords

import (
	"context"
	"encoding/json"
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
	tasks, err := d.Workers.WorkerTasks(ctx, sessionID)
	if err != nil {
		return nil, err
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
		unread := int64(bw.UnreadMessageCount)
		if d.IsWorker {
			// The board counts the coordinator's unread messages.
			if unread, err = d.unreadForReader(ctx, wid); err != nil {
				return nil, err
			}
		}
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
			UnreadMessages: unread,
			RepliesWaiting: int64(bw.RepliesWaiting),
			ResultsAhead:   rec.ResultsAhead,
			AttentionRank:  AttentionRank(string(bw.State)),
			StartedAt:      startedAt,
			UpdatedAt:      updatedAt,
			EndedAt:        endedAt,
			// An assignment is in the words of the session that reads it, unless it
			// was copied. The reason for a wait is the worker's.
			RowUntrusted: rec.TextCopied || bw.ParkedReason != "",
		}
		latest, found := taskByID[bw.LatestJobID]
		if bw.LatestJobID != "" && !found || bw.LatestJobID == "" && rec.NextRoundOrdinal > 1 {
			return nil, fmt.Errorf("worker %s has no job for its last round", wid)
		}
		workerAssignment(&row, rec, latest, taskByID)
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerId < out[j].WorkerId })
	return out, nil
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
	if rec.StopRequestedAt != "" {
		row.Stop, row.StopReason = strPtr("requested"), strPtr(rec.StopReason)
	}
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
	if row.State == string(api.WorkerStateWaiting) {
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
	_, msgs, err := d.Workers.WorkerRounds(ctx, workerID)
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
		// Loaded after the messages, so every message listed has a state.
		states, err := d.Workers.MessageStates(ctx, w.ID)
		if err != nil {
			return nil, err
		}
		roundByOrd := make(map[int64]workerrecords.Round, len(rounds))
		for _, r := range rounds {
			roundByOrd[r.Ordinal] = r
		}
		for _, m := range msgs {
			r := roundByOrd[m.RoundOrdinal]
			state := states[m.Seq]
			var openedRound, nextRound *int64
			if state.OpenedRound != 0 && state.OpenedRound != m.RoundOrdinal {
				openedRound = int64Ptr(state.OpenedRound)
			}
			if r.NextRound != 0 {
				nextRound = int64Ptr(r.NextRound)
			}
			var replyTo *string
			if len(m.ReplyTo) > 0 {
				targets, err := json.Marshal(m.ReplyTo)
				if err != nil {
					return nil, err
				}
				replyTo = strPtr(string(targets))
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
				ReplyState:   strPtr(string(m.ReplyState)),
				Unread:       boolInt64(d.unreadBy(m, state)),
				ReadAt:       strPtr(state.ReadAt),
				ReadState:    string(state.Read),
				OpenedRound:  openedRound,
				StartedBy:    strPtr(string(r.StartedBy)),
				NextRound:    nextRound,
				NextRefused:  strPtr(string(r.NextRefused)),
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
	rootID, rel, bare := projectroot.BindRecordedPath(roots, raw)
	if !bare {
		return rootID, rel
	}
	taskRootID = strings.TrimSpace(taskRootID)
	if _, ok := projectroot.RootRefByID(roots, taskRootID); len(roots) > 0 && !ok {
		return "", ""
	}
	return taskRootID, rel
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
