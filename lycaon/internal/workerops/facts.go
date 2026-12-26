// Package workerops carries out what a coordinator asks of its workers:
// instructing, shelving changes and reading history. Every operation reads
// the worker's state from workerstate, so admission agrees with what the
// roster shows.
package workerops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Jobs reads worker jobs.
type Jobs interface {
	Get(jobID string) (*api.WorkerTask, bool)
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
}

// Decisions reads a child session's pending decision.
type Decisions interface {
	Get(ctx context.Context, childSessionID string) (api.WorkerDecisionRequest, bool, error)
}

// Readiness reports a worker whose lane or latest landing needs recovery.
type Readiness func(ctx context.Context, actor workerrecords.Actor, workerID string) (recovery bool, err error)

// Reader gathers the facts a worker's state is derived from.
type Reader struct {
	Records   *workerrecords.Store
	Jobs      Jobs
	Decisions Decisions
	Readiness Readiness
	// PromotionInFlight reports a promotion or recovery in flight on a result
	// job's lineage. When nil, the reader falls back to the job's merge status.
	PromotionInFlight func(ctx context.Context, jobID string) (bool, error)
	// ApprovalWait reports a tool approval pending in the child session.
	ApprovalWait func(ctx context.Context, childSessionID string) bool
}

// Snapshot is one worker with its rounds, dispositions and derived state.
type Snapshot struct {
	Worker               workerrecords.Worker
	Rounds               []workerrecords.Round
	Dispositions         map[string]workerrecords.Disposition
	RoundChanges         map[string]workerstate.ResultChange
	Facts                workerstate.Facts
	View                 workerstate.View
	LatestResultRound    *workerrecords.Round
	LatestChangedSettled *workerrecords.Round
}

// Latest returns the worker's latest round, if any.
func (s Snapshot) Latest() (workerrecords.Round, bool) {
	if len(s.Rounds) == 0 {
		return workerrecords.Round{}, false
	}
	return s.Rounds[len(s.Rounds)-1], true
}

// LatestResult returns the newest round that settled with a result.
func (s Snapshot) LatestResult() (workerrecords.Round, bool) {
	if s.LatestResultRound != nil {
		return *s.LatestResultRound, true
	}
	for i := len(s.Rounds) - 1; i >= 0; i-- {
		if s.Rounds[i].SettledAt != "" && s.Rounds[i].ResultID != "" {
			return s.Rounds[i], true
		}
	}
	return workerrecords.Round{}, false
}

// RoundChange returns the derived change state for a settled round of snap.
func (s Snapshot) RoundChange(round workerrecords.Round) workerstate.ResultChange {
	if round.ResultID == "" {
		return workerstate.ResultChangeNone
	}
	if c, ok := s.RoundChanges[round.ResultID]; ok {
		return c
	}
	return workerstate.ResultChangeNone
}

// LatestChanged returns the newest settled round that recorded file changes.
func (s Snapshot) LatestChanged() (workerrecords.Round, bool) {
	if s.LatestChangedSettled != nil {
		return *s.LatestChangedSettled, true
	}
	for i := len(s.Rounds) - 1; i >= 0; i-- {
		if s.Rounds[i].SettledAt != "" && s.Rounds[i].ResultID != "" && s.RoundChange(s.Rounds[i]) != workerstate.ResultChangeNone {
			return s.Rounds[i], true
		}
	}
	return workerrecords.Round{}, false
}

// LatestOpenChange finds w's newest settled round whose file changes are open
// and derives whether workerstate.DeriveResult currently admits promoting it.
// Rounds already disposed in worker_result_dispositions are skipped without
// reading their jobs, and scanning stops as soon as the latest open change is
// found.
func (r Reader) LatestOpenChange(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker) (workerrecords.Round, bool, bool, error) {
	if w.ClosedAt != "" {
		return workerrecords.Round{}, false, false, nil
	}
	rounds, err := r.Records.Rounds(ctx, actor, w.ID)
	if err != nil {
		return workerrecords.Round{}, false, false, err
	}
	if len(rounds) == 0 {
		return workerrecords.Round{}, false, false, nil
	}
	dispositions, err := r.Records.Dispositions(ctx, actor, w.ID)
	if err != nil {
		return workerrecords.Round{}, false, false, err
	}
	dispByResult := make(map[string]workerrecords.Disposition, len(dispositions))
	for _, d := range dispositions {
		dispByResult[d.ResultID] = d
	}
	for i := len(rounds) - 1; i >= 0; i-- {
		round := rounds[i]
		if round.SettledAt == "" || round.ResultID == "" {
			continue
		}
		d := dispByResult[round.ResultID]
		// If the recorded disposition already settled the change, skip reading its job.
		if workerstate.RoundChange(workerstate.RoundChangeFacts{HasCheckpoint: true, ChangeState: d.ChangeState}) != workerstate.ResultChangeOpen {
			continue
		}
		rf, err := r.resultFactsForRound(ctx, rounds, dispByResult, i, false)
		if err != nil {
			return workerrecords.Round{}, false, false, err
		}
		if rf.Change != workerstate.ResultChangeOpen {
			continue
		}
		facts := workerstate.Facts{
			SessionUnusable: w.ChildSessionID == "",
		}
		if r.Readiness != nil {
			if facts.Recovery, err = r.Readiness(ctx, actor, w.ID); err != nil {
				return workerrecords.Round{}, false, false, err
			}
		}
		ops := workerstate.DeriveResult(facts, rf)
		return round, slices.Contains(ops, workerstate.OpPromote), true, nil
	}
	return workerrecords.Round{}, false, false, nil
}

// Read derives one worker's state.
func (r Reader) Read(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker) (Snapshot, error) {
	snap := Snapshot{
		Worker:       w,
		Dispositions: map[string]workerrecords.Disposition{},
		RoundChanges: map[string]workerstate.ResultChange{},
	}
	rounds, err := r.Records.Rounds(ctx, actor, w.ID)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Rounds = rounds
	dispositions, err := r.Records.Dispositions(ctx, actor, w.ID)
	if err != nil {
		return Snapshot{}, err
	}
	for _, d := range dispositions {
		snap.Dispositions[d.ResultID] = d
	}
	f := workerstate.Facts{
		Closed:  w.ClosedAt != "",
		Planned: w.LegID != "" && len(rounds) == 0,
		Role:    workerstate.RoleUnbound,
	}
	if w.LegID != "" || w.WorkflowWorkID != "" {
		f.Role = workerstate.RolePlanned
	}
	for _, round := range rounds {
		if round.ReviewSubject != "" {
			f.Role = workerstate.RoleReviewer
		}
		if round.SettledAt == "" || round.ResultID == "" {
			continue
		}
		job, _, err := r.readJob(ctx, round.JobID)
		if err != nil {
			return Snapshot{}, err
		}
		d := snap.Dispositions[round.ResultID]
		if api.WorkerTaskLegStatus(job) == string(api.CompletionLegStatusComplete) && d.AccountedAt == "" && !workeroutcomes.TaskResultStanding(&job).CarriesOn() {
			f.UnaccountedComplete = true
		}
		change := roundChange(round, job, d)
		snap.RoundChanges[round.ResultID] = change
		switch change {
		case workerstate.ResultChangeOpen:
			f.OpenChanges = true
		case workerstate.ResultChangeShelved:
			f.ShelvedChanges = true
		case workerstate.ResultChangeNone, workerstate.ResultChangeLanded, workerstate.ResultChangeRejected:
		}
	}
	// A worker that has run but lost its child session cannot work again.
	if !f.Closed && w.ChildSessionID == "" {
		for _, round := range rounds {
			f.SessionUnusable = f.SessionUnusable || round.SettledAt != ""
		}
	}
	if latest, ok := snap.Latest(); ok {
		f.Latest, err = r.round(ctx, w, latest, snap.Dispositions)
		if err != nil {
			return Snapshot{}, err
		}
	}
	if r.Readiness != nil && !f.Closed {
		if f.Recovery, err = r.Readiness(ctx, actor, w.ID); err != nil {
			return Snapshot{}, err
		}
	}
	snap.Facts = f
	snap.View = workerstate.Derive(f)
	return snap, nil
}

// ReadBounded derives one worker's state and loads at most recentLimit newest
// rounds (zero loads only the latest round when present), keeping query work
// independent of total round history.
func (r Reader) ReadBounded(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, recentLimit int) (Snapshot, error) {
	summary, err := r.Records.ReadStateSummary(ctx, actor, w.ID)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{
		Worker:               w,
		Dispositions:         map[string]workerrecords.Disposition{},
		RoundChanges:         map[string]workerstate.ResultChange{},
		LatestResultRound:    summary.LatestResult,
		LatestChangedSettled: summary.LatestChangedSettled,
	}
	if summary.LatestResult != nil {
		snap.Dispositions[summary.LatestResult.ResultID] = summary.LatestResultDisp
	}
	if summary.LatestChangedSettled != nil && summary.LatestChangedSettled.ResultID != "" {
		if _, exists := snap.Dispositions[summary.LatestChangedSettled.ResultID]; !exists {
			snap.Dispositions[summary.LatestChangedSettled.ResultID] = summary.LatestChangedDisp
		}
	}
	if recentLimit > 0 && summary.HasRounds {
		recent, rErr := r.Records.RoundsBefore(ctx, actor, w.ID, 0, recentLimit)
		if rErr != nil {
			return Snapshot{}, rErr
		}
		slices.Reverse(recent)
		snap.Rounds = recent
		disps, dErr := r.Records.Dispositions(ctx, actor, w.ID)
		if dErr != nil {
			return Snapshot{}, dErr
		}
		for _, d := range disps {
			snap.Dispositions[d.ResultID] = d
		}
	} else if summary.LatestRound != nil {
		snap.Rounds = []workerrecords.Round{*summary.LatestRound}
	}
	fillRoundChange := func(round workerrecords.Round) error {
		if round.SettledAt == "" || round.ResultID == "" {
			return nil
		}
		if _, exists := snap.RoundChanges[round.ResultID]; exists {
			return nil
		}
		job, _, jErr := r.readJob(ctx, round.JobID)
		if jErr != nil {
			return jErr
		}
		snap.RoundChanges[round.ResultID] = RoundChangeForJob(round, job, snap.Dispositions[round.ResultID])
		return nil
	}
	for _, round := range snap.Rounds {
		if err := fillRoundChange(round); err != nil {
			return Snapshot{}, err
		}
	}
	if summary.LatestResult != nil {
		if err := fillRoundChange(*summary.LatestResult); err != nil {
			return Snapshot{}, err
		}
	}
	if summary.LatestChangedSettled != nil {
		if err := fillRoundChange(*summary.LatestChangedSettled); err != nil {
			return Snapshot{}, err
		}
	}
	f := workerstate.Facts{
		Closed:         w.ClosedAt != "",
		Planned:        w.LegID != "" && !summary.HasRounds,
		Role:           workerstate.RoleUnbound,
		OpenChanges:    summary.HasOpenChanges,
		ShelvedChanges: summary.HasShelvedChanges,
	}
	if w.LegID != "" || w.WorkflowWorkID != "" {
		f.Role = workerstate.RolePlanned
	}
	if summary.HasReviewerRound {
		f.Role = workerstate.RoleReviewer
	}
	for _, jobID := range summary.UnaccountedJobs {
		job, _, err := r.readJob(ctx, jobID)
		if err != nil {
			return Snapshot{}, err
		}
		if api.WorkerTaskLegStatus(job) == string(api.CompletionLegStatusComplete) && !workeroutcomes.TaskResultStanding(&job).CarriesOn() {
			f.UnaccountedComplete = true
			break
		}
	}
	if !f.Closed && w.ChildSessionID == "" && summary.HasSettledRound {
		f.SessionUnusable = true
	}
	if summary.LatestRound != nil {
		f.Latest, err = r.round(ctx, w, *summary.LatestRound, snap.Dispositions)
		if err != nil {
			return Snapshot{}, err
		}
	}
	if r.Readiness != nil && !f.Closed {
		if f.Recovery, err = r.Readiness(ctx, actor, w.ID); err != nil {
			return Snapshot{}, err
		}
	}
	snap.Facts = f
	snap.View = workerstate.Derive(f)
	return snap, nil
}

// LatestResultJob names the job of the named worker's latest result. ok is
// false for a name with no worker or a worker with no result yet.
func (r Reader) LatestResultJob(ctx context.Context, actor workerrecords.Actor, name string) (string, bool, error) {
	w, err := r.Records.Resolve(ctx, actor, strings.TrimSpace(name))
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	snap, err := r.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return "", false, err
	}
	round, ok := snap.LatestResult()
	return round.JobID, ok, nil
}

// CountState counts the actor's session's workers in state.
func (r Reader) CountState(ctx context.Context, actor workerrecords.Actor, state workerstate.State) (int, error) {
	ids, err := r.StateResultJobIDs(ctx, actor, state)
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}

// StateResultJobIDs returns the latest result job ID (or worker ID when no round
// job ID exists) for each worker of actor's session currently in state.
func (r Reader) StateResultJobIDs(ctx context.Context, actor workerrecords.Actor, state workerstate.State) ([]string, error) {
	workers, err := r.Records.Workers(ctx, actor)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, w := range workers {
		snap, err := r.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return nil, err
		}
		if snap.View.State != state {
			continue
		}
		if round, ok := snap.LatestResult(); ok && strings.TrimSpace(round.JobID) != "" {
			ids = append(ids, strings.TrimSpace(round.JobID))
		} else {
			ids = append(ids, strings.TrimSpace(w.ID))
		}
	}
	return ids, nil
}

// WorkerStoppedWithWorkLeft reports whether the worker that produced resultID
// is open, has no round running or queued, and whose latest settled round did
// not complete its assignment (P32).
func (r Reader) WorkerStoppedWithWorkLeft(ctx context.Context, actor workerrecords.Actor, resultID string) (string, bool, error) {
	if r.Records == nil || strings.TrimSpace(resultID) == "" {
		return "", false, nil
	}
	ref, err := r.Records.Result(ctx, actor, strings.TrimSpace(resultID))
	if errors.Is(err, workerrecords.ErrResultNotFound) || errors.Is(err, workerrecords.ErrWorkerClosed) || errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	w, err := r.Records.Worker(ctx, actor, ref.WorkerID)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if w.ClosedAt != "" {
		return w.Name, false, nil
	}
	snap, err := r.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return "", false, err
	}
	latest, ok := snap.Latest()
	if !ok || latest.SettledAt == "" {
		return w.Name, false, nil
	}
	fact, err := r.roundFact(ctx, w, snap.Dispositions, latest)
	if err != nil {
		return "", false, err
	}
	return w.Name, workeroutcomes.WorkerRoundStoppedWithWorkLeft(fact), nil
}

// roundFact reads one round as the fact worker outcomes derive from.
func (r Reader) roundFact(ctx context.Context, w workerrecords.Worker, dispositions map[string]workerrecords.Disposition, round workerrecords.Round) (workeroutcomes.WorkerRoundFact, error) {
	job, _, err := r.readJob(ctx, round.JobID)
	if err != nil {
		return workeroutcomes.WorkerRoundFact{}, err
	}
	disp := dispositions[round.ResultID]
	return workeroutcomes.WorkerRoundFact{
		WorkerRecordID: w.ID,
		WorkerHandle:   w.Name,
		WorkerClosed:   w.ClosedAt != "",
		JobID:          round.JobID,
		AgentType:      job.AgentType,
		Round:          int(round.Ordinal),
		Settled:        round.SettledAt != "",
		JobStatus:      job.Status,
		ResultID:       round.ResultID,
		CheckpointID:   round.CheckpointID,
		Result:         job.Result,
		NextRound:      int(round.NextRound),
		NextRefused:    round.NextRefused,
		Accounted:      disp.AccountedAt != "",
		ChangeState:    disp.ChangeState,
		WriteScope:     job.EffectiveScope().IsWrite(),
		MergeStatus:    job.MergeStatus,
	}, nil
}

// readJob returns false without an error when there is no such job.
func (r Reader) readJob(ctx context.Context, jobID string) (api.WorkerTask, bool, error) {
	if r.Jobs == nil {
		return api.WorkerTask{}, false, nil
	}
	job, ok, err := r.Jobs.ReadTask(ctx, jobID)
	if err != nil || !ok || job == nil {
		return api.WorkerTask{}, false, err
	}
	return *job, true, nil
}

// PrerequisitePending reports a job one of whose producers has no ready
// assignment yet. A long-lived producer is judged on its latest round and
// whether any settled result still has open or shelved changes.
func PrerequisitePending(ctx context.Context, producerState func(context.Context, string) (workerrecords.ProducerState, error), lookup func(context.Context, string) (*api.WorkerTask, bool, error), job api.WorkerTask) (bool, error) {
	for _, id := range job.AfterWorkers {
		state, err := producerState(ctx, id)
		if err != nil {
			return false, err
		}
		upstream, _, err := lookup(ctx, state.LatestJobID)
		if err != nil {
			return false, err
		}
		if !api.WorkerAssignmentReady(state.Facts(upstream)) {
			return true, nil
		}
	}
	return false, nil
}

func (r Reader) round(ctx context.Context, w workerrecords.Worker, latest workerrecords.Round, dispositions map[string]workerrecords.Disposition) (*workerstate.Round, error) {
	job, found, err := r.readJob(ctx, latest.JobID)
	if err != nil {
		return nil, err
	}
	out := &workerstate.Round{Settled: latest.SettledAt != ""}
	if out.Settled {
		out.Reported = slices.Contains(api.AllCompletionLegStatusValues(), api.CompletionLegStatus(api.WorkerTaskLegStatus(job)))
		if latest.ResultID != "" {
			out.Unaccounted = dispositions[latest.ResultID].AccountedAt == ""
		}
		return out, nil
	}
	child := w.ChildSessionID
	if child != "" && r.Decisions != nil {
		dec, ok, err := r.Decisions.Get(ctx, child)
		if err != nil {
			return nil, err
		}
		out.DecisionPending = ok && dec.WorkerID == latest.JobID
	}
	if found {
		switch job.Status {
		case api.WorkerStatusHeld:
			// A job suspended on its decision is held too; it waits on the
			// coordinator's answer, not on a prerequisite.
			out.Held = !out.DecisionPending
		case api.WorkerStatusPending:
			// A job waits on its prerequisites before it queues for a slot.
			waiting, err := PrerequisitePending(ctx, r.Records.ProducerStateForJob, r.Jobs.ReadTask, job)
			if err != nil {
				return nil, err
			}
			out.Held, out.Queued = waiting, !waiting
		case api.WorkerStatusWaiting:
			out.Parked = true
		case api.WorkerStatusRunning, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		default:
			return nil, fmt.Errorf("workerops: unknown worker status %q", job.Status)
		}
	}
	if child != "" && r.ApprovalWait != nil {
		out.ApprovalWait = r.ApprovalWait(ctx, child)
	}
	return out, nil
}

// ResultFacts gathers the host facts for one result of snap.
func (r Reader) ResultFacts(ctx context.Context, snap Snapshot, resultID string) (workerstate.ResultFacts, error) {
	idx := -1
	for i := range snap.Rounds {
		if snap.Rounds[i].ResultID == resultID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return workerstate.ResultFacts{}, nil
	}
	latestUnsettled := snap.Facts.Latest != nil && !snap.Facts.Latest.Settled
	return r.resultFactsForRound(ctx, snap.Rounds, snap.Dispositions, idx, latestUnsettled)
}

// resultFactsForRound is the single production builder of workerstate.ResultFacts
// from a worker's rounds, dispositions, and round index.
func (r Reader) resultFactsForRound(
	ctx context.Context,
	rounds []workerrecords.Round,
	dispositions map[string]workerrecords.Disposition,
	idx int,
	latestUnsettled bool,
) (workerstate.ResultFacts, error) {
	round := rounds[idx]
	disp := dispositions[round.ResultID]
	job, _, err := r.readJob(ctx, round.JobID)
	if err != nil {
		return workerstate.ResultFacts{}, err
	}
	change := roundChange(round, job, disp)
	rf := workerstate.ResultFacts{
		Settled:    round.SettledAt != "",
		Change:     change,
		Reviewable: round.CheckpointID != "",
		Accounted:  disp.AccountedAt != "",
	}
	for _, later := range rounds[idx+1:] {
		if later.SettledAt == "" {
			rf.LaterRoundUnsettled = true
			break
		}
	}
	if !rf.LaterRoundUnsettled && latestUnsettled {
		rf.LaterRoundUnsettled = true
	}
	if rf.Change != workerstate.ResultChangeNone {
		inFlight, err := r.lineagePromotionInFlightRounds(ctx, rounds, dispositions, idx)
		if err != nil {
			return workerstate.ResultFacts{}, err
		}
		rf.PromotionInFlight = inFlight
	}
	return rf, nil
}

// ResultOps derives the operations admitted on one result of snap.
func (r Reader) ResultOps(ctx context.Context, snap Snapshot, resultID string) ([]workerstate.Operation, error) {
	rf, err := r.ResultFacts(ctx, snap, resultID)
	if err != nil {
		return nil, err
	}
	return workerstate.DeriveResult(snap.Facts, rf), nil
}

func (r Reader) lineagePromotionInFlightRounds(ctx context.Context, rounds []workerrecords.Round, dispositions map[string]workerrecords.Disposition, idx int) (bool, error) {
	for i := idx; i >= 0; i-- {
		rd := rounds[i]
		d := dispositions[rd.ResultID]
		if i != idx {
			dispChange := workerstate.RoundChange(workerstate.RoundChangeFacts{HasCheckpoint: true, ChangeState: d.ChangeState})
			if dispChange == workerstate.ResultChangeLanded || dispChange == workerstate.ResultChangeRejected {
				continue
			}
		}
		if i == idx {
			inFlight, err := r.jobPromotionInFlight(ctx, rd.JobID)
			if err != nil || inFlight {
				return inFlight, err
			}
			continue
		}
		job, _, err := r.readJob(ctx, rd.JobID)
		if err != nil {
			return false, err
		}
		change := roundChange(rd, job, d)
		if change == workerstate.ResultChangeNone || change == workerstate.ResultChangeLanded || change == workerstate.ResultChangeRejected {
			continue
		}
		inFlight, err := r.jobPromotionInFlight(ctx, rd.JobID)
		if err != nil || inFlight {
			return inFlight, err
		}
	}
	return false, nil
}

func (r Reader) jobPromotionInFlight(ctx context.Context, jobID string) (bool, error) {
	if r.PromotionInFlight != nil {
		return r.PromotionInFlight(ctx, jobID)
	}
	job, ok, err := r.readJob(ctx, jobID)
	if err != nil || !ok {
		return false, err
	}
	return job.MergeStatus == api.WorkerMergeStatusApplying || job.MergeStatus == api.WorkerMergeStatusRebasing, nil
}

// RoundChangeForJob derives a settled round's change state from its round
// record, job facts, and recorded disposition.
func RoundChangeForJob(round workerrecords.Round, job api.WorkerTask, disp workerrecords.Disposition) workerstate.ResultChange {
	return workerstate.RoundChange(workerstate.RoundChangeFacts{
		HasCheckpoint: round.CheckpointID != "",
		ChangeState:   disp.ChangeState,
		WriteScope:    job.EffectiveScope().IsWrite(),
		MergeStatus:   api.WorkerMergeStatus(strings.TrimSpace(string(job.MergeStatus))),
	})
}

func roundChange(round workerrecords.Round, job api.WorkerTask, disp workerrecords.Disposition) workerstate.ResultChange {
	return RoundChangeForJob(round, job, disp)
}
