package coordinationrecords

import (
	"context"
	"encoding/json"
	"slices"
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

type visibleWorker struct {
	bw    api.BoardWorker
	rec   workerrecords.Worker
	actor workerrecords.Actor
}

func (d Deps) collectBoardAndRecords(ctx context.Context, sessionID string, onlyWorkerID string, onlyParentSession string, actor workerrecords.Actor, seen map[string]bool) ([]visibleWorker, error) {
	if sessionID == "" {
		return nil, nil
	}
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
	var out []visibleWorker
	for _, bw := range boardWorkers {
		wid := strings.TrimSpace(bw.WorkerID)
		if wid == "" && bw.ChildSessionID != "" {
			wid = strings.TrimSpace(recByChild[bw.ChildSessionID].ID)
		}
		if wid == "" {
			// Stable worker_id is required; never substitute display Name.
			continue
		}
		if onlyWorkerID != "" && wid != onlyWorkerID {
			continue
		}
		rec := recByID[wid]
		if onlyParentSession != "" && strings.TrimSpace(rec.SessionID) != onlyParentSession {
			continue
		}
		if seen[wid] {
			continue
		}
		seen[wid] = true
		bw.WorkerID = wid
		out = append(out, visibleWorker{bw: bw, rec: rec, actor: actor})
	}
	return out, nil
}

func (d Deps) readWorkers(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkersRow, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil
	}
	readerSess := d.readerSession()
	seen := map[string]bool{}
	var visible []visibleWorker
	if d.IsWorker {
		selfRows, err := d.collectBoardAndRecords(ctx, d.selfParentSession(), workerID, "", d.selfActor(), seen)
		if err != nil {
			return nil, err
		}
		visible = append(visible, selfRows...)
		ownRows, err := d.collectBoardAndRecords(ctx, readerSess, "", readerSess, d.coordinatorActor(), seen)
		if err != nil {
			return nil, err
		}
		visible = append(visible, ownRows...)
	} else {
		ownRows, err := d.collectBoardAndRecords(ctx, readerSess, "", "", d.coordinatorActor(), seen)
		if err != nil {
			return nil, err
		}
		visible = append(visible, ownRows...)
	}
	filterID, _ := req.Equal["worker_id"].(string)
	out := make([]recordrelations.WorkersRow, 0, len(visible))
	for _, item := range visible {
		bw, rec := item.bw, item.rec
		wid := bw.WorkerID
		if filterID != "" && wid != filterID {
			continue
		}
		unread := int64(bw.UnreadMessageCount)
		if item.actor.Role == workerrecords.RoleWorker {
			// The board counts the coordinator's unread messages.
			var err error
			if unread, err = d.unreadForReader(ctx, item.actor, wid); err != nil {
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
			RowUntrusted:   about != "" || bw.ParkedReason != "",
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerId < out[j].WorkerId })
	return out, nil
}

// unreadBy reports whether m is outstanding for actor's side.
func unreadBy(actor workerrecords.Actor, m workerrecords.Message, state workerrecords.MessageState) bool {
	return m.RecipientRole == actor.Role && state.Read == workerrecords.ReadStateUnread
}

func (d Deps) unreadForReader(ctx context.Context, actor workerrecords.Actor, workerID string) (int64, error) {
	snap, err := d.Workers.WorkerRounds(ctx, actor, workerID)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, m := range snap.Messages {
		n += boolInt64(unreadBy(actor, m, snap.MessageStates[m.Seq]))
	}
	return n, nil
}

type visibleWorkerRecord struct {
	worker workerrecords.Worker
	actor  workerrecords.Actor
}

func (d Deps) visibleWorkerRecords(ctx context.Context) ([]visibleWorkerRecord, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	readerSess := d.readerSession()
	seen := map[string]bool{}
	var out []visibleWorkerRecord
	if d.IsWorker {
		parentRecs, err := d.Workers.WorkerRecords(ctx, d.selfParentSession())
		if err != nil {
			return nil, err
		}
		for _, w := range parentRecs {
			if w.ID != workerID || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			out = append(out, visibleWorkerRecord{worker: w, actor: d.selfActor()})
		}
		ownRecs, err := d.Workers.WorkerRecords(ctx, readerSess)
		if err != nil {
			return nil, err
		}
		for _, w := range ownRecs {
			if strings.TrimSpace(w.SessionID) != readerSess || seen[w.ID] {
				continue
			}
			seen[w.ID] = true
			out = append(out, visibleWorkerRecord{worker: w, actor: d.coordinatorActor()})
		}
		return out, nil
	}
	ownRecs, err := d.Workers.WorkerRecords(ctx, readerSess)
	if err != nil {
		return nil, err
	}
	for _, w := range ownRecs {
		if seen[w.ID] {
			continue
		}
		seen[w.ID] = true
		out = append(out, visibleWorkerRecord{worker: w, actor: d.coordinatorActor()})
	}
	return out, nil
}

// readWorkerRounds reads round messages without accounting for any pending result.
func (d Deps) readWorkerRounds(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerRoundsRow, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil
	}
	visible, err := d.visibleWorkerRecords(ctx)
	if err != nil {
		return nil, err
	}
	filterID, _ := req.Equal["worker_id"].(string)
	var out []recordrelations.WorkerRoundsRow
	for _, item := range visible {
		w, actor := item.worker, item.actor
		if filterID != "" && w.ID != filterID {
			continue
		}
		snap, err := d.Workers.WorkerRounds(ctx, actor, w.ID)
		if err != nil {
			return nil, err
		}
		roundByOrd := make(map[int64]workerrecords.Round, len(snap.Rounds))
		for _, r := range snap.Rounds {
			roundByOrd[r.Ordinal] = r
		}
		for _, m := range snap.Messages {
			r := roundByOrd[m.RoundOrdinal]
			state := snap.MessageStates[m.Seq]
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
				Unread:       boolInt64(unreadBy(actor, m, state)),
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

func (d Deps) visibleWorkerTasks(ctx context.Context) ([]api.WorkerTask, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	readerSess := d.readerSession()
	seen := map[string]bool{}
	var out []api.WorkerTask
	if d.IsWorker {
		parentTasks, err := d.Workers.WorkerTasks(ctx, d.selfParentSession())
		if err != nil {
			return nil, err
		}
		for _, task := range parentTasks {
			if strings.TrimSpace(task.WorkerRecordID) != workerID || seen[task.ID] {
				continue
			}
			seen[task.ID] = true
			out = append(out, task)
		}
		ownTasks, err := d.Workers.WorkerTasks(ctx, readerSess)
		if err != nil {
			return nil, err
		}
		for _, task := range ownTasks {
			if strings.TrimSpace(task.ParentSessionID) != readerSess || seen[task.ID] {
				continue
			}
			seen[task.ID] = true
			out = append(out, task)
		}
		return out, nil
	}
	ownTasks, err := d.Workers.WorkerTasks(ctx, readerSess)
	if err != nil {
		return nil, err
	}
	for _, task := range ownTasks {
		if seen[task.ID] {
			continue
		}
		seen[task.ID] = true
		out = append(out, task)
	}
	return out, nil
}

func (d Deps) readWorkerReports(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerReportsRow, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil
	}
	tasks, err := d.visibleWorkerTasks(ctx)
	if err != nil {
		return nil, err
	}
	filterTaskID, _ := req.Equal["task_id"].(string)
	var out []recordrelations.WorkerReportsRow
	for _, task := range tasks {
		if filterTaskID != "" && task.ID != filterTaskID {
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
	tasks, err := d.visibleWorkerTasks(ctx)
	if err != nil {
		return nil, err
	}
	readPathsByJob := map[string][]string{}
	addBoardReadPaths := func(sessionID string) error {
		if sessionID == "" {
			return nil
		}
		boardWorkers, err := d.Workers.BoardWorkers(ctx, sessionID)
		if err != nil {
			return err
		}
		for _, bw := range boardWorkers {
			if bw.LatestJobID != "" && len(bw.ReadPaths) > 0 {
				readPathsByJob[bw.LatestJobID] = bw.ReadPaths
			}
		}
		return nil
	}
	if err := addBoardReadPaths(d.readerSession()); err != nil {
		return nil, err
	}
	if d.IsWorker && d.selfParentSession() != d.readerSession() {
		if err := addBoardReadPaths(d.selfParentSession()); err != nil {
			return nil, err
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

func (d Deps) reservationScopeSessions() []string {
	var scopes []string
	if own := d.readerSession(); own != "" {
		scopes = append(scopes, own)
	}
	if d.IsWorker {
		if parent := d.selfParentSession(); parent != "" && !slices.Contains(scopes, parent) {
			scopes = append(scopes, parent)
		}
	}
	return scopes
}

func (d Deps) readPathReservations(ctx context.Context, req recordrelations.Request) ([]recordrelations.PathReservationsRow, error) {
	filterTaskID, _ := req.Equal["task_id"].(string)
	type resKey struct{ path, taskID string }
	seen := map[resKey]bool{}
	var out []recordrelations.PathReservationsRow
	for _, scope := range d.reservationScopeSessions() {
		entries, err := d.Workers.Reservations(ctx, scope)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if filterTaskID != "" && e.JobID != filterTaskID {
				continue
			}
			k := resKey{path: e.Path, taskID: e.JobID}
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, recordrelations.PathReservationsRow{
				Path:         e.Path,
				TaskId:       e.JobID,
				LegLabel:     strPtr(e.LegLabel),
				RowUntrusted: true,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].TaskId < out[j].TaskId
	})
	return out, nil
}
