// Package workerroster projects a coordinator's workers into the bounded
// roster its every request carries. Each row reads the same derived state
// admission uses, so the roster never shows a worker as able to do something
// the host would refuse.
package workerroster

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Bounds keep the roster small; the full story is a worker_history read.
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
	State                  workerstate.State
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
	Result   *Result
	// ResultOps are the operations admitted on Result from workerstate.DeriveResult.
	ResultOps []workerstate.Operation
	// EarlierUnresolvedCount counts earlier settled results with changes
	// neither landed nor rejected.
	EarlierUnresolvedCount int
	Read                   Paths
	Changed                Paths

	asked    *api.WorkerDecisionRequest
	askedJob string
}

// Result is the worker's latest result and what became of it.
type Result struct {
	Handle string
	// Status is the round's actual terminal status (complete, partial, blocked, failed).
	Status string
	// Disposition is unaccounted, accounted, landed, rejected, shelved, or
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

// Touches reports the paths a job's worker has read.
type Touches interface {
	Paths(jobID string) []string
}

// Source gathers rows for a coordinator session.
type Source struct {
	Reader  workerops.Reader
	Touches Touches
	// Shown records the questions each request frame shows.
	Shown          *ShownQuestions
	ChangedSummary func(jobID string) (*api.ChangedPathSummary, bool)
}

// Build returns the roster for a coordinator session, bounded to MaxRows.
// Closed workers are left out; rows needing the coordinator come first.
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

// WorkerRecord pairs a worker's ledger row with the board row derived from
// workerstate at the same snapshot.
type WorkerRecord struct {
	Worker workerrecords.Worker
	Board  api.BoardWorker
}

func boardWorkerFromRow(row Row) api.BoardWorker {
	w := api.BoardWorker{
		WorkerID: row.WorkerID, ChildSessionID: row.ChildSessionID,
		LatestJobID: row.LatestJobID, Round: row.Round,
		Name: row.Name, AgentType: row.Agent, ScopeMode: row.ScopeMode,
		WorkspaceState: row.WorkspaceState,
		State:          api.WorkerState(row.State), Reason: api.WorkerStateReason(row.Reason),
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
	return w
}

// Board returns every open worker in the session for the board, in roster
// order.
func (s Source) Board(ctx context.Context, sessionID string) ([]api.BoardWorker, error) {
	rows, err := s.rows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]api.BoardWorker, 0, len(rows))
	for _, row := range rows {
		out = append(out, boardWorkerFromRow(row))
	}
	return out, nil
}

func (s Source) recordForWorker(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker) (WorkerRecord, error) {
	snap, err := s.Reader.ReadBounded(ctx, actor, w, MaxRoundPathScan)
	if err != nil {
		return WorkerRecord{}, err
	}
	row, err := s.row(ctx, actor, snap)
	if err != nil {
		return WorkerRecord{}, err
	}
	return WorkerRecord{
		Worker: snap.Worker,
		Board:  boardWorkerFromRow(row),
	}, nil
}

// Record returns one worker's record in sessionID (open or closed) paired with
// its board row derived from workerstate at the same snapshot, without reading
// sibling workers.
func (s Source) Record(ctx context.Context, sessionID, workerID string) (WorkerRecord, bool, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	w, err := s.Reader.Records.Worker(ctx, actor, workerID)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return WorkerRecord{}, false, nil
	}
	if err != nil {
		return WorkerRecord{}, false, err
	}
	rec, err := s.recordForWorker(ctx, actor, w)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	return rec, true, nil
}

// BoardWorker returns one open worker's board row in sessionID without reading
// sibling workers.
func (s Source) BoardWorker(ctx context.Context, sessionID, workerID string) (api.BoardWorker, bool, error) {
	rec, ok, err := s.Record(ctx, sessionID, workerID)
	if err != nil || !ok || rec.Board.State == api.WorkerStateClosed {
		return api.BoardWorker{}, false, err
	}
	return rec.Board, true, nil
}

// AllRecords returns every worker in the session (open and closed) paired with
// its board row derived from workerstate at the same snapshot.
func (s Source) AllRecords(ctx context.Context, sessionID string) ([]WorkerRecord, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	workers, err := s.Reader.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	out := make([]WorkerRecord, 0, len(workers))
	for _, w := range workers {
		rec, err := s.recordForWorker(ctx, actor, w)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// LatestResultForWorker maps the job of one open worker's latest result to its
// name and handle without reading sibling workers.
func (s Source) LatestResultForWorker(ctx context.Context, sessionID, workerID string) (map[string]overlayplan.LatestResult, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	w, err := s.Reader.Records.Worker(ctx, actor, workerID)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return map[string]overlayplan.LatestResult{}, nil
	}
	if err != nil {
		return nil, err
	}
	snap, err := s.Reader.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]overlayplan.LatestResult{}
	if snap.View.State == workerstate.Closed {
		return out, nil
	}
	if round, ok := snap.LatestResult(); ok {
		out[round.JobID] = overlayplan.LatestResult{Worker: w.Name, Handle: round.ResultID}
	}
	return out, nil
}

// LatestResults maps the job of each open worker's latest result to the
// worker's name and that result's handle.
func (s Source) LatestResults(ctx context.Context, sessionID string) (map[string]overlayplan.LatestResult, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	workers, err := s.Reader.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	out := map[string]overlayplan.LatestResult{}
	for _, w := range workers {
		snap, err := s.Reader.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return nil, err
		}
		if snap.View.State == workerstate.Closed {
			continue
		}
		if round, ok := snap.LatestResult(); ok {
			out[round.JobID] = overlayplan.LatestResult{Worker: w.Name, Handle: round.ResultID}
		}
	}
	return out, nil
}

func (s Source) rows(ctx context.Context, sessionID string) ([]Row, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	workers, err := s.Reader.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	var rows []Row
	for _, w := range workers {
		snap, err := s.Reader.ReadBounded(ctx, actor, w, MaxRoundPathScan)
		if err != nil {
			return nil, err
		}
		if snap.View.State == workerstate.Closed {
			continue
		}
		row, err := s.row(ctx, actor, snap)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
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

// priority orders states by how much they need the coordinator.
func priority(s workerstate.State) int {
	order := []workerstate.State{
		workerstate.Asking, workerstate.Recovering, workerstate.Failed, workerstate.Delivered,
		workerstate.Working, workerstate.Waiting, workerstate.Planned, workerstate.Idle,
	}
	if i := slices.Index(order, s); i >= 0 {
		return i
	}
	return len(order)
}

func (s Source) row(ctx context.Context, actor workerrecords.Actor, snap workerops.Snapshot) (Row, error) {
	w := snap.Worker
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
	}
	if latest, has := snap.Latest(); has {
		row.LatestJobID = latest.JobID
		row.Round = int(latest.Ordinal)
		if s.Reader.Jobs != nil {
			if job, found := s.Reader.Jobs.Get(latest.JobID); found && job != nil {
				row.ParkedReason = job.ParkedReason
				row.ParkedUntilAt = job.ParkedUntilAt
			}
		}
	}
	counts, err := s.Reader.Records.MessageCounts(ctx, actor, w.ID)
	if err != nil {
		return Row{}, err
	}
	row.UnreadMessageCount = counts.UnreadCoordinatorCount
	row.RepliesWaiting = counts.RepliesWaiting
	row.MessageHistoryRevision = counts.MessageHistoryRevision
	about, err := s.about(ctx, actor, snap)
	if err != nil {
		return Row{}, err
	}
	row.About = about
	if row.State == workerstate.Asking && s.Reader.Decisions != nil && w.ChildSessionID != "" {
		req, ok, err := s.Reader.Decisions.Get(ctx, w.ChildSessionID)
		if err != nil {
			return Row{}, err
		}
		if ok {
			row.Question = clip(req.Question)
			if latest, has := snap.Latest(); has {
				row.asked, row.askedJob = &req, latest.JobID
			}
		}
	}
	if snap.Facts.OpenChanges || snap.Facts.ShelvedChanges {
		dispositions, err := s.Reader.Records.Dispositions(ctx, actor, w.ID)
		if err != nil {
			return Row{}, err
		}
		for _, d := range dispositions {
			snap.Dispositions[d.ResultID] = d
		}
	}
	if round, ok := snap.LatestResult(); ok {
		d := snap.Dispositions[round.ResultID]
		disp := workerrecords.ResultDisposition(d.ChangeState, round.CheckpointID, d.AccountedAt)
		status := ""
		if s.Reader.Jobs != nil {
			if job, found := s.Reader.Jobs.Get(round.JobID); found && job != nil {
				status = string(api.WorkerTaskLegStatus(*job))
			}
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
	var read, changed []string
	for _, round := range snap.Rounds[start:] {
		if s.Touches != nil {
			read = append(read, s.Touches.Paths(round.JobID)...)
		}
		changed = append(changed, s.changedPaths(round.JobID)...)
	}
	row.Read, row.Changed = bound(read), bound(changed)
	return row, nil
}

func (s Source) workspaceState(ctx context.Context, actor workerrecords.Actor, snap workerops.Snapshot) (api.WorkerRosterWorkspaceState, error) {
	if snap.Facts.Recovery || snap.View.State == workerstate.Recovering {
		return api.WorkerRosterWorkspaceStateRecovering, nil
	}
	if snap.Worker.ScopeMode != workerrecords.ScopeWrite {
		return api.WorkerRosterWorkspaceStateShared, nil
	}
	prep, hadPrep, err := s.Reader.Records.LatestPreparation(ctx, actor, snap.Worker.ID)
	if err != nil {
		return "", err
	}
	if latest, ok := snap.Latest(); ok && latest.SettledAt == "" && s.Reader.Jobs != nil {
		if job, found := s.Reader.Jobs.Get(latest.JobID); found && job != nil && job.WorkspacePreparation != nil {
			return api.WorkerRosterWorkspaceStatePreparing, nil
		}
	}
	if !hadPrep && len(snap.Rounds) == 0 {
		return api.WorkerRosterWorkspaceStatePreparing, nil
	}
	if prior, ok := snap.LatestChanged(); ok && prior.ResultID != "" {
		change := snap.Dispositions[prior.ResultID].ChangeState
		if hadPrep && (prep.SourceResultID == prior.ResultID || (prior.SettledAt != "" && prep.CreatedAt >= prior.SettledAt)) {
			switch change {
			case workerrecords.ChangeLanded:
				return api.WorkerRosterWorkspaceStateRefreshed, nil
			case workerrecords.ChangeRejected:
				return api.WorkerRosterWorkspaceStateReset, nil
			}
		} else if !hadPrep && change == workerrecords.ChangeRejected {
			return api.WorkerRosterWorkspaceStateReset, nil
		}
	} else if prep.BindingGeneration > 1 {
		start, _, err := s.Reader.Records.StartBase(ctx, actor, snap.Worker.ID)
		if err != nil {
			return "", err
		}
		if start.RejectedBefore(prep.CreatedAt) {
			return api.WorkerRosterWorkspaceStateReset, nil
		}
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

func stateLabel(state workerstate.State, reason workerstate.Reason) string {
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

func (s Source) changedPaths(jobID string) []string {
	if s.Reader.Jobs == nil {
		return nil
	}
	job, ok := s.Reader.Jobs.Get(jobID)
	if !ok || job == nil || job.Result == nil || job.Result.ChangeReport == nil {
		return nil
	}
	return job.Result.ChangeReport.ChangedPaths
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
			"question": row.Question, "parked_reason": strings.TrimSpace(row.ParkedReason),
			"shelve_reason": row.ShelveReason,
			"read":          row.Read.Shown, "read_omitted": row.Read.Omitted,
			"changed": row.Changed.Shown, "changed_omitted": row.Changed.Omitted,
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
		if r.SettledAt == "" || r.ResultID == "" || r.CheckpointID == "" {
			continue
		}
		if !laterUnsettled && latest != nil && r.ResultID == latest.Handle {
			continue
		}
		switch snap.Dispositions[r.ResultID].ChangeState {
		case "", workerrecords.ChangeShelved:
			count++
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
