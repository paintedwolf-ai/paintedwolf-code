// Package workerops carries out what a coordinator asks of its workers:
// instructing, shelving changes and reading history. Every operation reads
// the worker's state from workerstate, so admission agrees with what the
// roster shows.
package workerops

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Jobs reads worker jobs.
type Jobs interface {
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
}

// Decisions reads a child session's pending decision.
type Decisions interface {
	Get(ctx context.Context, childSessionID string) (api.WorkerDecisionRequest, bool, error)
}

// Landings finds landings that have not settled.
type Landings interface {
	// LandingUnsettled reports one, besides a job's own, that shares changes
	// with its result.
	LandingUnsettled(ctx context.Context, jobID string) (bool, error)
}

// Reader gathers the facts a worker's state is derived from.
type Reader struct {
	Records   *workerrecords.Store
	Jobs      Jobs
	Decisions Decisions
	Readiness workeroutcomes.WorkerReadiness
	// Landings finds landings under way. Nil knows only the job's own.
	Landings Landings
	// ApprovalWait reports a tool approval pending in the child session.
	ApprovalWait func(ctx context.Context, childSessionID string) (bool, error)
}

// Snapshot is one worker with its rounds, dispositions and derived state.
type Snapshot struct {
	Worker               workerrecords.Worker
	Rounds               []workerrecords.Round
	Dispositions         map[string]workerrecords.Disposition
	RoundChanges         map[string]workerstate.ResultChange
	LatestJob            *api.WorkerTask
	LatestResultJob      *api.WorkerTask
	Facts                workerstate.Facts
	View                 workerstate.View
	LatestResultRound    *workerrecords.Round
	LatestChangedSettled *workerrecords.Round
	// UnreadableResults are the handles of results nobody accounted for whose job cannot be read.
	UnreadableResults []string
}

// ClearableResults are the unreadable results that keep the worker from
// another round until they are acknowledged.
func (s Snapshot) ClearableResults() []string {
	if s.View.Reason != workerstate.ReasonResultUnread || !s.View.Admits(workerstate.OpAccount) {
		return nil
	}
	return s.UnreadableResults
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

// Read derives one worker's state with all its rounds.
func (r Reader) Read(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker) (Snapshot, error) {
	return r.read(ctx, actor, w, func(latest int64) ([]workerrecords.Round, error) {
		var older []workerrecords.Round
		for before := latest; before > 1; {
			page, err := r.Records.RoundsBefore(ctx, actor, w.ID, before, workerrecords.MaxPageRounds)
			if err != nil {
				return nil, err
			}
			if len(page) == 0 {
				break
			}
			older = append(older, page...)
			before = page[len(page)-1].Ordinal
		}
		return older, nil
	})
}

// ReadBounded derives one worker's state and loads at most recentLimit newest
// rounds (zero loads only the latest round when present). A damaged job never
// fails the read: when the state depends on it, the state says that it cannot
// be read.
func (r Reader) ReadBounded(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, recentLimit int) (Snapshot, error) {
	return r.read(ctx, actor, w, func(latest int64) ([]workerrecords.Round, error) {
		if recentLimit <= 1 || latest <= 1 {
			return nil, nil
		}
		return r.Records.RoundsBefore(ctx, actor, w.ID, latest, recentLimit-1)
	})
}

// read derives one worker's state. olderRounds lists rounds before the latest
// one, newest first, so a round that starts meanwhile is left out.
func (r Reader) read(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, olderRounds func(latest int64) ([]workerrecords.Round, error)) (Snapshot, error) {
	summary, err := r.Records.ReadStateSummary(ctx, actor, w.ID)
	if err != nil {
		return Snapshot{}, err
	}
	jobs := r.readable()
	reader := workeroutcomes.StateReader{Jobs: jobs, Decisions: r.Decisions, ApprovalWait: r.ApprovalWait, Readiness: r.Readiness}
	state, err := reader.Observe(ctx, actor, w, summary, nil)
	if err != nil {
		return Snapshot{}, err
	}
	facts := state.Facts
	var unreadable []string
	for _, id := range summary.UnaccountedJobs {
		if !jobs.unreadable[id] {
			continue
		}
		names, found, err := r.Records.NamesByJob(ctx, id)
		if err != nil {
			return Snapshot{}, err
		}
		facts.ResultUnreadable = true
		if found && names.Handle != "" {
			unreadable = append(unreadable, names.Handle)
		}
	}
	if latest := summary.LatestRound; latest != nil && jobs.unreadable[latest.JobID] {
		facts.LatestUnreadable = true
	}
	snap := Snapshot{
		Worker:               w,
		Dispositions:         map[string]workerrecords.Disposition{},
		RoundChanges:         map[string]workerstate.ResultChange{},
		LatestJob:            state.LatestJob,
		LatestResultJob:      state.LatestResultJob,
		Facts:                facts,
		View:                 workerstate.Derive(facts),
		UnreadableResults:    unreadable,
		LatestResultRound:    summary.LatestResult,
		LatestChangedSettled: summary.LatestChangedSettled,
	}
	if latest := summary.LatestRound; latest != nil {
		older, err := olderRounds(latest.Ordinal)
		if err != nil {
			return Snapshot{}, err
		}
		slices.Reverse(older)
		snap.Rounds = older
		snap.Rounds = append(snap.Rounds, *latest)
	}
	if err := r.readDispositions(ctx, actor, &snap, summary); err != nil {
		return Snapshot{}, err
	}
	settled := slices.Clone(snap.Rounds)
	for _, round := range []*workerrecords.Round{summary.LatestResult, summary.LatestChangedSettled} {
		if round != nil {
			settled = append(settled, *round)
		}
	}
	for _, round := range settled {
		if _, seen := snap.RoundChanges[round.ResultID]; seen || round.SettledAt == "" || round.ResultID == "" {
			continue
		}
		job, err := snap.roundJob(ctx, jobs, round.JobID)
		if err != nil {
			return Snapshot{}, err
		}
		snap.RoundChanges[round.ResultID] = RoundChangeForJob(round, job, snap.Dispositions[round.ResultID])
	}
	return snap, nil
}

// readDispositions gives snap what was decided about the results of its rounds.
// The summary holds the standing of the latest result and the latest changes,
// but not why changes were shelved.
func (r Reader) readDispositions(ctx context.Context, actor workerrecords.Actor, snap *Snapshot, summary workerrecords.StateSummary) error {
	if changed := summary.LatestChangedSettled; changed != nil && changed.ResultID != "" {
		snap.Dispositions[changed.ResultID] = summary.LatestChangedDisp
	}
	if summary.LatestResult != nil {
		snap.Dispositions[summary.LatestResult.ResultID] = summary.LatestResultDisp
	}
	if len(snap.Rounds) <= 1 && !snap.Facts.ShelvedChanges {
		return nil
	}
	recorded, err := r.Records.Dispositions(ctx, actor, snap.Worker.ID)
	if err != nil {
		return err
	}
	for _, d := range recorded {
		snap.Dispositions[d.ResultID] = d
	}
	return nil
}

// roundJob reads the job of one of the worker's rounds, empty when nothing of
// it can be read.
func (s Snapshot) roundJob(ctx context.Context, jobs readableJobs, jobID string) (api.WorkerTask, error) {
	for _, job := range []*api.WorkerTask{s.LatestJob, s.LatestResultJob} {
		if job != nil && job.ID == jobID {
			return *job, nil
		}
	}
	job, _, err := jobs.ReadTask(ctx, jobID)
	if err != nil || job == nil {
		return api.WorkerTask{}, err
	}
	return *job, nil
}

// LatestResultJob names the job of the latest result of a worker given by its
// id or name. ok is false when there is no such worker or no result yet.
func (r Reader) LatestResultJob(ctx context.Context, actor workerrecords.Actor, ref string) (string, bool, error) {
	w, err := ResolveWorker(ctx, r.Records, actor, ref)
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

// WorkerView reads the state of the worker with this name, closed ones too,
// and the operations it admits.
func (r Reader) WorkerView(ctx context.Context, actor workerrecords.Actor, name string) (workerstate.View, error) {
	w, err := r.Records.ResolveIdentity(ctx, actor, name)
	if err != nil {
		return workerstate.View{}, err
	}
	snap, err := r.ReadBounded(ctx, actor, w, 0)
	return snap.View, err
}

// CountState counts the actor's session's workers in state.
func (r Reader) CountState(ctx context.Context, actor workerrecords.Actor, state api.WorkerState) (int, error) {
	ids, err := r.StateResultJobIDs(ctx, actor, state)
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}

// StateResultJobIDs returns the latest result job ID (or worker ID when no round
// job ID exists) for each worker of actor's session currently in state.
func (r Reader) StateResultJobIDs(ctx context.Context, actor workerrecords.Actor, state api.WorkerState) ([]string, error) {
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
// not complete its assignment.
func (r Reader) WorkerStoppedWithWorkLeft(ctx context.Context, actor workerrecords.Actor, resultID string) (string, bool, error) {
	if r.Records == nil || strings.TrimSpace(resultID) == "" {
		return "", false, nil
	}
	ref, err := r.Records.Result(ctx, actor, strings.TrimSpace(resultID))
	if errors.Is(err, workerrecords.ErrResultNotFound) || errors.Is(err, workerrecords.ErrWorkerNotFound) {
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
	if !ok {
		return w.Name, false, nil
	}
	need, err := r.need(ctx, snap, latest)
	if db.IsDamaged(err) {
		// No later read says more, and what the worker left says nothing on
		// whether its result can be accounted for.
		return w.Name, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return w.Name, need.StoppedWithWorkLeft, nil
}

// need is what a worker's latest round asks of the coordinator. It reads the
// job through ReadTask so a read failure is never mistaken for a missing job.
func (r Reader) need(ctx context.Context, snap Snapshot, latest workerrecords.Round) (workeroutcomes.CoordinatorNeed, error) {
	found, ok, err := r.readJob(ctx, latest.JobID)
	if err != nil {
		return workeroutcomes.CoordinatorNeed{}, err
	}
	var job *api.WorkerTask
	if ok {
		job = &found
	}
	return workeroutcomes.NeedOf(snap.Worker.ClosedAt != "", latest, job, snap.Dispositions[latest.ResultID]), nil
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

// readableJobs reads what a damaged job still holds and notes which jobs could
// not be read whole. Any other failure stays an error.
type readableJobs struct {
	jobs       Jobs
	unreadable map[string]bool
}

func (r Reader) readable() readableJobs {
	return readableJobs{jobs: r.Jobs, unreadable: map[string]bool{}}
}

func (j readableJobs) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if j.jobs == nil {
		return nil, false, nil
	}
	stored, found, err := j.jobs.ReadTask(ctx, jobID)
	job, damaged, err := jobstate.ReadableTask(stored, err)
	if db.IsDamaged(err) {
		j.unreadable[jobID] = true
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if damaged || job != nil && job.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		j.unreadable[jobID] = true
	}
	return job, found || damaged, nil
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
	change := RoundChangeForJob(round, job, disp)
	rf := workerstate.ResultFacts{
		Settled:    round.SettledAt != "",
		Change:     change,
		Reviewable: round.SealedCheckpoint() != "",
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
		inFlight, err := r.landingUnsettled(ctx, round.JobID)
		if err != nil {
			return workerstate.ResultFacts{}, err
		}
		for _, earlier := range rounds[:idx] {
			if inFlight {
				break
			}
			earlierJob, ok, err := r.readJob(ctx, earlier.JobID)
			if err != nil {
				return workerstate.ResultFacts{}, err
			}
			if ok && earlierJob.MergeStatus == api.WorkerMergeStatusApplying {
				inFlight = true
			}
		}
		rf.PromotionInFlight = inFlight
	}
	return rf, nil
}

// ResultOps derives the operations admitted on one result of snap. A result
// that depends on a damaged job admits none.
func (r Reader) ResultOps(ctx context.Context, snap Snapshot, resultID string) ([]workerstate.Operation, error) {
	rf, err := r.ResultFacts(ctx, snap, resultID)
	if ctx.Err() == nil && db.IsDamaged(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return workerstate.DeriveResult(snap.Facts, rf), nil
}

func (r Reader) landingUnsettled(ctx context.Context, jobID string) (bool, error) {
	job, ok, err := r.readJob(ctx, jobID)
	if err != nil {
		return false, err
	}
	if ok && job.MergeStatus == api.WorkerMergeStatusApplying {
		return true, nil
	}
	if r.Landings == nil {
		return false, nil
	}
	return r.Landings.LandingUnsettled(ctx, jobID)
}

// RoundChangeForJob derives a settled round's change state from its round
// record, job facts, and recorded disposition.
func RoundChangeForJob(round workerrecords.Round, job api.WorkerTask, disp workerrecords.Disposition) workerstate.ResultChange {
	return workerstate.RoundChange(workerstate.RoundChangeFacts{
		HasCheckpoint: round.SealedCheckpoint() != "",
		ChangeState:   disp.ChangeState,
		WriteScope:    job.EffectiveScope().IsWrite(),
		MergeStatus:   api.WorkerMergeStatus(strings.TrimSpace(string(job.MergeStatus))),
	})
}
