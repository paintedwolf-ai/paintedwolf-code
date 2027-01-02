// Package workerroster projects a coordinator's workers into the bounded
// roster its every request carries. Each row reads the same derived state
// admission uses, so the roster never shows a worker as able to do something
// the host would refuse.
package workerroster

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Bounds keep the roster small; the full story is read from the worker records.
const (
	MaxRows          = 12
	MaxPaths         = 6
	MaxAboutRune     = 160
	MaxRoundPathScan = 32
)

// Row is one worker as the coordinator's request shows it.
type Row struct {
	WorkerID               string
	ChildSessionID         string
	LatestJobID            string
	Round                  int
	Name                   string
	Agent                  string
	ScopeMode              string
	WorkspaceState         api.WorkerRosterWorkspaceState
	State                  api.WorkerState
	Reason                 workerstate.Reason
	StateLabel             string
	DispositionLabel       string
	WorkspaceLabel         string
	UpdatedAt              string
	ParkedReason           string
	ParkedUntilAt          string
	ShelveReason           string
	UnreadMessageCount     int
	RepliesWaiting         int
	MessageHistoryRevision int64
	// About is what the worker is on: its latest instruction, else its brief.
	About string
	// Question is the pending decision a worker in asking waits on.
	Question string
	// QuestionID is its key in decision_requests.
	QuestionID string
	// QuestionCut says that Question leaves out text or offered options.
	QuestionCut bool
	Result      *Result
	// TakesInstruction reports that the worker's state admits an instruction.
	TakesInstruction bool
	// ResultOps are the operations admitted on Result from workerstate.DeriveResult.
	ResultOps []workerstate.Operation
	// EarlierUnresolvedCount counts earlier settled results with changes
	// neither landed nor rejected.
	EarlierUnresolvedCount int
	// UnreadableResults are the results to acknowledge before the worker takes another round.
	UnreadableResults []string
	// CancelsRound is true when a stop cancels an active or queued round rather than closing the worker.
	CancelsRound bool
	// Read holds the worker's most recently read files, newest first, bounded
	// to MaxPaths, with Omitted counting earlier distinct reads left out.
	Read    Paths
	Changed Paths

	asked    *api.WorkerDecisionRequest
	askedJob string
}

// Result is the worker's latest result and what became of it.
type Result struct {
	Handle string
	// Status is the round's actual terminal status (complete, partial, blocked, failed).
	Status string
	// Disposition is unaccounted, accounted, landed, undone, rejected, shelved, or
	// open for changes neither landed, rejected nor shelved.
	Disposition string
}

// Paths is a bounded path list and how many it left out.
type Paths struct {
	Shown   []string
	Omitted int
}

// Roster is the bounded set of rows and how many workers it left out.
type Roster struct {
	Rows    []Row
	Omitted int
}

// Source gathers rows for a coordinator session.
type Source struct {
	Reader workerops.Reader
	// ReadPaths returns up to limit distinct files a worker's child session has
	// read, most recently read first, and how many earlier reads were left out.
	ReadPaths   func(ctx context.Context, childSessionID string, limit int) ([]string, int, error)
	Preparation func(jobID string) *api.WorkspacePreparation
	// Shown records the questions each request frame shows.
	Shown          *ShownQuestions
	ChangedSummary func(jobID string) (*api.ChangedPathSummary, bool)
	// ResultUnreadable reports a round whose saved changes were missing or damaged when last opened.
	ResultUnreadable func(jobID string) bool
}

// Build returns the roster for a coordinator session, bounded to MaxRows.
// Closed workers with nothing left to decide are left out; rows needing the
// coordinator come first.
func (s Source) Build(ctx context.Context, sessionID string) (Roster, error) {
	rows, err := s.rows(ctx, sessionID)
	if err != nil {
		return Roster{}, err
	}
	out := Roster{Rows: rows}
	if len(rows) > MaxRows {
		out.Rows, out.Omitted = rows[:MaxRows], len(rows)-MaxRows
	}
	return out, nil
}

// Board returns every worker visible on the roster (every open worker plus
// closed workers with decidable changes) in roster order.
func (s Source) Board(ctx context.Context, sessionID string) ([]api.BoardWorker, error) {
	rows, err := s.rows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]api.BoardWorker, 0, len(rows))
	for _, row := range rows {
		w := api.BoardWorker{
			WorkerID: row.WorkerID, ChildSessionID: row.ChildSessionID,
			LatestJobID: row.LatestJobID, Round: row.Round,
			Name: row.Name, AgentType: row.Agent, ScopeMode: row.ScopeMode,
			WorkspaceState: row.WorkspaceState,
			State:          row.State, Reason: api.WorkerStateReason(row.Reason),
			StateLabel: row.StateLabel, WorkspaceLabel: row.WorkspaceLabel, UpdatedAt: row.UpdatedAt,
			About: row.About, Question: row.Question,
			ParkedReason: row.ParkedReason, ParkedUntilAt: row.ParkedUntilAt,
			ShelveReason: row.ShelveReason, UnreadMessageCount: row.UnreadMessageCount,
			RepliesWaiting: row.RepliesWaiting, MessageHistoryRevision: row.MessageHistoryRevision,
			ReadPaths: row.Read.Shown, ReadOmitted: row.Read.Omitted,
			ChangedPaths: row.Changed.Shown, ChangedOmitted: row.Changed.Omitted,
		}
		if row.Result != nil {
			w.ResultHandle = row.Result.Handle
			w.ResultDisposition = api.WorkerResultDisposition(row.Result.Disposition)
			w.DispositionLabel = row.DispositionLabel
		}
		out = append(out, w)
	}
	return out, nil
}

// listedOnRoster reports whether a worker stays visible to the coordinator:
// every open worker, plus any closed worker whose derived view still admits a
// change decision (open or shelved changes).
func listedOnRoster(view workerstate.View) bool {
	if view.State != api.WorkerStateClosed {
		return true
	}
	return view.Admits(workerstate.OpPromote) || view.Admits(workerstate.OpReject) || view.Admits(workerstate.OpShelve)
}

// MergePlan groups recorded paths under the results that carry them.
func (s Source) MergePlan(ctx context.Context, sessionID string, tasks []api.WorkerTask) (overlayplan.Plan, error) {
	results, err := s.LatestResults(ctx, sessionID, tasks, "")
	if err != nil {
		return overlayplan.Plan{}, err
	}
	return overlayplan.Build(results), nil
}

// LatestResults reads open results against one session's job inventory. A worker
// whose rounds cannot be read keeps its place without a handle.
func (s Source) LatestResults(ctx context.Context, sessionID string, tasks []api.WorkerTask, previewJob string) ([]overlayplan.LatestResult, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	workers, err := s.Reader.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	jobs := make(map[string]api.WorkerTask, len(tasks))
	for _, task := range tasks {
		jobs[task.ID] = task
	}
	var results []overlayplan.LatestResult
	for _, w := range workers {
		rounds, err := s.Reader.LatestOpenChange(ctx, actor, w, jobs, previewJob)
		if err != nil && !db.IsDamaged(err) {
			return nil, err
		}
		if err != nil {
			slog.WarnContext(ctx, "read a worker's open results", "worker_id", w.ID, "error", err)
			results = append(results, overlayplan.LatestResult{Worker: w.Name})
			continue
		}
		if len(rounds) == 0 {
			continue
		}
		result := overlayplan.LatestResult{Worker: w.Name, Handle: rounds[0].ResultID}
		for _, round := range rounds {
			result.Jobs = append(result.Jobs, jobs[round.JobID])
		}
		results = append(results, result)
	}
	return results, nil
}

func (s Source) rows(ctx context.Context, sessionID string) ([]Row, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	workers, err := s.Reader.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	var rows []Row
	for _, w := range workers {
		row, listed, err := s.listed(ctx, actor, w)
		if err != nil && !db.IsDamaged(err) {
			return nil, err
		}
		if err != nil {
			slog.WarnContext(ctx, "read a worker's state", "worker_id", w.ID, "error", err)
			row, listed = unreadableRow(w), w.ClosedAt == ""
		}
		if listed {
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := priority(rows[i].State), priority(rows[j].State); a != b {
			return a < b
		}
		if rows[i].UpdatedAt != rows[j].UpdatedAt {
			return rows[i].UpdatedAt > rows[j].UpdatedAt
		}
		return rows[i].Name < rows[j].Name
	})
	return rows, nil
}

func (s Source) listed(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker) (Row, bool, error) {
	snap, err := s.Reader.ReadBounded(ctx, actor, w, MaxRoundPathScan)
	if err != nil || !listedOnRoster(snap.View) {
		return Row{}, false, err
	}
	row, err := s.row(ctx, actor, snap)
	return row, true, err
}

// unreadableRow keeps the place of a worker whose stored values are damaged.
func unreadableRow(w workerrecords.Worker) Row {
	view := workerstate.Recovering()
	return Row{
		WorkerID: w.ID, ChildSessionID: w.ChildSessionID, Name: w.Name, Agent: w.AgentType, ScopeMode: w.ScopeMode,
		State: view.State, Reason: view.Reason, StateLabel: stateLabel(view.State, view.Reason),
		WorkspaceState: api.WorkerRosterWorkspaceStateUnreadable, WorkspaceLabel: workspaceLabel(api.WorkerRosterWorkspaceStateUnreadable),
		UpdatedAt: w.UpdatedAt, About: clip(w.Charter.Goal),
	}
}

// attentionRanks orders the states by how much they need the coordinator, the
// most urgent first.
var attentionRanks = map[api.WorkerState]int{
	api.WorkerStateAsking: 0, api.WorkerStateRecovering: 1, api.WorkerStateFailed: 2, api.WorkerStateDelivered: 3, api.WorkerStateClosed: 4,
	api.WorkerStateWorking: 5, api.WorkerStateWaiting: 6, api.WorkerStatePlanned: 7, api.WorkerStateIdle: 8,
}

// AttentionRank returns the roster's attention rank for a listed worker state,
// or (0, false) when state is not in the roster order.
func AttentionRank(s api.WorkerState) (int, bool) {
	rank, ok := attentionRanks[s]
	return rank, ok
}

// priority orders states by how much they need the coordinator.
func priority(s api.WorkerState) int {
	if rank, ok := AttentionRank(s); ok {
		return rank
	}
	return len(attentionRanks)
}

func (s Source) row(ctx context.Context, actor workerrecords.Actor, snap workerops.Snapshot) (Row, error) {
	w := snap.Worker
	latest, hasLatest := snap.Latest()
	wsState, err := s.workspaceState(ctx, actor, snap)
	if err != nil {
		return Row{}, err
	}
	row := Row{
		WorkerID:       w.ID,
		ChildSessionID: w.ChildSessionID,
		Name:           w.Name, Agent: w.AgentType, ScopeMode: w.ScopeMode,
		WorkspaceState: wsState,
		State:          snap.View.State, Reason: snap.View.Reason,
		StateLabel:     stateLabel(snap.View.State, snap.View.Reason),
		WorkspaceLabel: workspaceLabel(wsState),
		UpdatedAt:      latestActivityAt(snap),

		TakesInstruction:  snap.View.Admits(workerstate.OpInstruct),
		UnreadableResults: snap.ClearableResults(),
		CancelsRound:      snap.View.Admits(workerstate.OpCancel),
	}
	if hasLatest {
		row.LatestJobID = latest.JobID
		row.Round = int(latest.Ordinal)
		if job := snap.LatestJob; job != nil {
			row.ParkedReason = job.ParkedReason
			row.ParkedUntilAt = job.ParkedUntilAt
		}
	}
	unread, err := s.Reader.Records.Messages.UnreadCoordinatorCount(ctx, actor, w.ID)
	if err != nil {
		return Row{}, err
	}
	row.UnreadMessageCount = unread
	repliesWaiting, err := s.Reader.Records.Messages.RepliesWaitingCount(ctx, actor, w.ID)
	if err != nil {
		return Row{}, err
	}
	row.RepliesWaiting = repliesWaiting
	historyRevision, err := s.Reader.Records.Messages.HistoryRevision(ctx, actor, w.ID)
	if err != nil {
		return Row{}, err
	}
	row.MessageHistoryRevision = historyRevision
	about, err := s.about(ctx, actor, snap)
	if err != nil {
		return Row{}, err
	}
	row.About = about
	if row.State == api.WorkerStateAsking && s.Reader.Decisions != nil && w.ChildSessionID != "" {
		req, ok, err := s.Reader.Decisions.Get(ctx, w.ChildSessionID)
		if err != nil {
			return Row{}, err
		}
		if ok {
			row.Question, row.QuestionID = clip(req.Question), req.DecisionID
			row.QuestionCut = len(req.Options) > 0 || row.Question != strings.TrimSpace(req.Question)
			if latest, has := snap.Latest(); has {
				row.asked, row.askedJob = &req, latest.JobID
			}
		}
	}
	if round, ok := snap.LatestResult(); ok {
		d := snap.Dispositions[round.ResultID]
		disp := workerrecords.ResultDisposition(d.Current(), round.FileResult, d.AccountedAt)
		status := ""
		if job := snap.LatestResultJob; job != nil {
			status = string(api.WorkerTaskLegStatus(*job))
		}
		row.Result = &Result{Handle: round.ResultID, Status: status, Disposition: disp}
		row.DispositionLabel = dispositionLabel(disp)
		row.ShelveReason = d.ShelveReason
		ops, err := s.Reader.ResultOps(ctx, snap, round.ResultID)
		if err != nil {
			return Row{}, err
		}
		row.ResultOps = ops
	}
	row.EarlierUnresolvedCount = countEarlierUnresolved(snap, row.Result)
	start := 0
	if len(snap.Rounds) > MaxRoundPathScan {
		start = len(snap.Rounds) - MaxRoundPathScan
	}
	if s.ReadPaths != nil && w.ChildSessionID != "" {
		shown, omitted, err := s.ReadPaths(ctx, w.ChildSessionID, MaxPaths)
		if err != nil {
			return Row{}, err
		}
		row.Read = boundWithOmitted(shown, omitted)
	}
	var changed []string
	for _, round := range snap.Rounds[start:] {
		paths, err := s.changedPaths(ctx, snap, round.JobID)
		if err != nil {
			return Row{}, err
		}
		changed = append(changed, paths...)
	}
	row.Changed = bound(changed)
	return row, nil
}

func (s Source) workspaceState(ctx context.Context, actor workerrecords.Actor, snap workerops.Snapshot) (api.WorkerRosterWorkspaceState, error) {
	if snap.Facts.Recovery != workerstate.NoRecovery {
		return api.WorkerRosterWorkspaceStateRecovering, nil
	}
	prep, hadPrep, err := s.Reader.Records.LatestPreparation(ctx, actor, snap.Worker.ID)
	if err != nil {
		return "", err
	}
	latestJob := snap.LatestJob
	latest, hasLatest := snap.Latest()
	if hasLatest {
		switch workerrecords.WorkspaceKindOf(latestJob) {
		case api.WorkerWorkspaceKindUnreadable:
			return api.WorkerRosterWorkspaceStateUnreadable, nil
		case api.WorkerWorkspaceKindProject, api.WorkerWorkspaceKindReviewedState:
			return api.WorkerRosterWorkspaceStateShared, nil
		case api.WorkerWorkspaceKindOwnFolder:
		}
	} else if snap.Worker.ScopeMode != workerrecords.ScopeWrite && !hadPrep {
		return api.WorkerRosterWorkspaceStateShared, nil
	}
	if hasLatest && latest.SettledAt == "" && latestJob != nil && latestJob.WorkspacePreparation != nil {
		return api.WorkerRosterWorkspaceStatePreparing, nil
	}
	if hasLatest && latest.SettledAt != "" && latestJob != nil && !latestJob.EffectiveScope().IsWrite() && strings.TrimSpace(latestJob.WorkspaceRoot) == "" {
		return "", nil
	}
	if !hadPrep && len(snap.Rounds) == 0 {
		return api.WorkerRosterWorkspaceStatePreparing, nil
	}
	if prior, ok := snap.LatestChanged(); ok && prior.ResultID != "" {
		disposition := snap.Dispositions[prior.ResultID]
		change := disposition.Current()
		if hadPrep && (prep.SourceResultID == prior.ResultID || (prior.SettledAt != "" && prep.CreatedAt >= prior.SettledAt)) {
			switch change {
			case workerrecords.ChangeLanded:
				return api.WorkerRosterWorkspaceStateRefreshed, nil
			case workerrecords.ChangeUndone:
				if prep.CreatedAt >= disposition.UndoneAt {
					return api.WorkerRosterWorkspaceStateRefreshed, nil
				}
			case workerrecords.ChangeRejected:
				return api.WorkerRosterWorkspaceStateReset, nil
			}
		} else if !hadPrep && change == workerrecords.ChangeRejected {
			return api.WorkerRosterWorkspaceStateReset, nil
		}
		// A round in progress replaces the damaged result with its own.
		if (change == "" || change == workerrecords.ChangeShelved) && latest.SettledAt != "" && s.ResultUnreadable != nil && s.ResultUnreadable(prior.JobID) {
			return api.WorkerRosterWorkspaceStateUnreadable, nil
		}
	} else if prep.StartLeftOut {
		return api.WorkerRosterWorkspaceStateReset, nil
	}
	return api.WorkerRosterWorkspaceStateRetained, nil
}

func latestActivityAt(snap workerops.Snapshot) string {
	best := snap.Worker.UpdatedAt
	if latest, ok := snap.Latest(); ok {
		if latest.SettledAt > best {
			best = latest.SettledAt
		}
		if latest.CreatedAt > best {
			best = latest.CreatedAt
		}
	}
	return best
}

func stateLabel(state api.WorkerState, reason workerstate.Reason) string {
	base := strings.ReplaceAll(string(state), "_", " ")
	if reason == "" {
		return base
	}
	return base + " (" + strings.ReplaceAll(string(reason), "_", " ") + ")"
}

func dispositionLabel(disp string) string {
	switch disp {
	case "unaccounted":
		return "unaccounted"
	case "accounted":
		return "accounted for"
	case "open":
		return "changes open"
	case "landed":
		return "changes landed"
	case "undone":
		return "changes undone by a rewind"
	case "rejected":
		return "changes rejected"
	case "shelved":
		return "changes shelved"
	default:
		return strings.ReplaceAll(disp, "_", " ")
	}
}

func workspaceLabel(ws api.WorkerRosterWorkspaceState) string {
	switch ws {
	case api.WorkerRosterWorkspaceStateShared:
		return "shared read view"
	case api.WorkerRosterWorkspaceStateRetained:
		return "workspace retained"
	case api.WorkerRosterWorkspaceStatePreparing:
		return "preparing workspace"
	case api.WorkerRosterWorkspaceStateRefreshed:
		return "workspace refreshed"
	case api.WorkerRosterWorkspaceStateReset:
		return "workspace reset"
	case api.WorkerRosterWorkspaceStateRecovering:
		return "workspace recovering"
	case api.WorkerRosterWorkspaceStateUnreadable:
		return "saved changes missing or damaged"
	default:
		return string(ws)
	}
}

// about is the latest instruction a worker was started with, else its brief.
func (s Source) about(ctx context.Context, actor workerrecords.Actor, snap workerops.Snapshot) (string, error) {
	if latest, ok := snap.Latest(); ok && latest.InstructionLastSeq > 0 {
		msgs, err := s.Reader.Records.Messages.History(ctx, actor, snap.Worker.ID, latest.InstructionLastSeq+1, 1)
		if err != nil {
			return "", err
		}
		if len(msgs) > 0 && strings.TrimSpace(msgs[0].Body) != "" {
			return clip(msgs[0].Body), nil
		}
	}
	return clip(snap.Worker.Charter.Goal), nil
}

func (s Source) changedPaths(ctx context.Context, snap workerops.Snapshot, jobID string) ([]string, error) {
	if s.Reader.Jobs == nil {
		return nil, nil
	}
	var job *api.WorkerTask
	switch {
	case snap.LatestJob != nil && snap.LatestJob.ID == jobID:
		job = snap.LatestJob
	case snap.LatestResultJob != nil && snap.LatestResultJob.ID == jobID:
		job = snap.LatestResultJob
	default:
		earlier, ok, err := s.Reader.Jobs.ReadTask(ctx, jobID)
		if ctx.Err() == nil && db.IsDamaged(err) {
			return nil, nil
		}
		if err != nil || !ok {
			return nil, err
		}
		job = earlier
	}
	if job == nil || job.Result == nil || job.Result.ChangeReport == nil {
		return nil, nil
	}
	return job.Result.ChangeReport.ChangedPaths, nil
}

// bound dedupes paths in first-seen order and keeps MaxPaths of them.
func bound(paths []string) Paths {
	seen := map[string]bool{}
	var unique []string
	for _, p := range paths {
		if p = strings.TrimSpace(p); p != "" && !seen[p] {
			seen[p] = true
			unique = append(unique, p)
		}
	}
	if len(unique) > MaxPaths {
		return Paths{Shown: unique[:MaxPaths], Omitted: len(unique) - MaxPaths}
	}
	return Paths{Shown: unique}
}

func boundWithOmitted(paths []string, extraOmitted int) Paths {
	p := bound(paths)
	if extraOmitted > 0 {
		p.Omitted += extraOmitted
	}
	return p
}

// clip keeps the first line of text within MaxAboutRune runes.
func clip(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = strings.TrimSpace(text[:i]) + " …"
	}
	if r := []rune(text); len(r) > MaxAboutRune {
		text = string(r[:MaxAboutRune]) + "…"
	}
	return text
}

// Vars renders the roster for templates: one map per row.
func (r Roster) Vars() []map[string]any {
	out := make([]map[string]any, 0, len(r.Rows))
	for _, row := range r.Rows {
		m := map[string]any{
			"name": row.Name, "agent": row.Agent, "scope_mode": row.ScopeMode,
			"workspace_state": string(row.WorkspaceState), "workspace_label": row.WorkspaceLabel,
			"state": string(row.State), "reason": strings.ReplaceAll(string(row.Reason), "_", " "),
			"state_label": row.StateLabel, "updated_at": row.UpdatedAt, "about": row.About,
			"question": row.Question, "question_id": row.QuestionID, "question_cut": row.QuestionCut, "parked_reason": strings.TrimSpace(row.ParkedReason),
			"shelve_reason": row.ShelveReason,
			"read":          row.Read.Shown, "read_omitted": row.Read.Omitted,
			"changed": row.Changed.Shown, "changed_omitted": row.Changed.Omitted,
			"takes_instruction": row.TakesInstruction, "has_conversation": row.ChildSessionID != "",
			"awaits_acknowledgement": row.Reason == workerstate.ReasonUnaccounted,
		}
		if row.Result != nil {
			m["result_handle"] = row.Result.Handle
			m["result_status"] = row.Result.Status
			m["result_disposition"] = row.Result.Disposition
			m["disposition_label"] = row.DispositionLabel
			ops := make([]string, 0, len(row.ResultOps))
			for _, op := range row.ResultOps {
				ops = append(ops, string(op))
			}
			m["result_ops"] = ops
		}
		if len(row.UnreadableResults) > 0 {
			m["unreadable_results"] = row.UnreadableResults
		}
		if row.CancelsRound {
			m["cancels_round"] = true
		}
		if row.EarlierUnresolvedCount > 0 {
			m["earlier_unresolved_count"] = row.EarlierUnresolvedCount
		}
		out = append(out, m)
	}
	return out
}

// countEarlierUnresolved counts earlier settled results with open or shelved
// changes. While a later round is unsettled, every settled result is earlier;
// between rounds, results before the latest result are earlier.
func countEarlierUnresolved(snap workerops.Snapshot, latest *Result) int {
	laterUnsettled := snap.Facts.Latest != nil && !snap.Facts.Latest.Settled
	count := 0
	for _, r := range snap.Rounds {
		if r.SettledAt == "" || r.ResultID == "" {
			continue
		}
		if !laterUnsettled && latest != nil && r.ResultID == latest.Handle {
			continue
		}
		switch snap.RoundChange(r) {
		case workerstate.ResultChangeOpen, workerstate.ResultChangeShelved:
			count++
		case workerstate.ResultChangeNone, workerstate.ResultChangeLanded, workerstate.ResultChangeRejected:
		}
	}
	return count
}

// Template builds the roster as template rows for a request frame.
func (s Source) Template(ctx context.Context, sessionID string) ([]map[string]any, int, error) {
	r, err := s.Build(ctx, sessionID)
	if err != nil {
		return nil, 0, err
	}
	s.Shown.record(sessionID, r.Rows)
	return r.Vars(), r.Omitted, nil
}
