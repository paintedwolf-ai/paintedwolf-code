// Package commandrun decides when a watched read-only command runs again and
// which of its runs a subscription may believe.
package commandrun

import (
	"maps"
	"slices"
	"time"
)

const (
	// DefaultAllowance is how many runs one subscription may cause.
	DefaultAllowance = 100
	// maxResourceLimits is how many runs in a row may hit a limit.
	maxResourceLimits = 3
)

// staleRetrySteps is how many scheduler steps pass before each run that
// follows a stale one. A stale run after the last of them ends the command.
var staleRetrySteps = [...]int{1, 2, 4, 8}

// Outcome is how one run ended.
type Outcome string

const (
	// OutcomeCompleted is the only outcome with an exit status.
	OutcomeCompleted Outcome = "completed"
	// OutcomeRefused is a refusal that a later change can lift.
	OutcomeRefused Outcome = "refused"
	// OutcomeCeiling is a refusal that every run would meet again.
	OutcomeCeiling       Outcome = "ceiling_exceeded"
	OutcomeAuthorityLost Outcome = "authority_lost"
	OutcomeCanceled      Outcome = "canceled"
	OutcomeResourceLimit Outcome = "resource_limit"
	// OutcomeIncomplete is a run that the end of the host cut off.
	OutcomeIncomplete Outcome = "incomplete"
	// OutcomeHostError is a fault of the host. It says nothing about the
	// command.
	OutcomeHostError Outcome = "host_error"
)

// cutOff reports whether the run stopped before it read everything.
func (o Outcome) cutOff() bool {
	return o == OutcomeCanceled || o == OutcomeResourceLimit || o == OutcomeIncomplete
}

// EndReason is why the runner ends a subscription.
type EndReason string

const (
	EndRunLimit        EndReason = "run_limit"
	EndUnsettledInputs EndReason = "unsettled_inputs"
	EndResourceLimit   EndReason = "resource_limit"
	EndAuthorityLost   EndReason = "authority_lost"
	EndCeilingExceeded EndReason = "ceiling_exceeded"
	// EndTooManyInputs is a run that read more than can be followed.
	EndTooManyInputs EndReason = "budget"
	// EndUnfollowed is a result that depends on something no notice comes for.
	EndUnfollowed EndReason = "no_dependency_model"
	// EndHostError is a fault of the host while it ran the command.
	EndHostError EndReason = "host_error"
)

// Result is what a completed run left.
type Result struct {
	ExitStatus   int    `json:"exit_status"`
	StdoutDigest string `json:"stdout_digest"`
	StderrDigest string `json:"stderr_digest"`
}

// Observation is one run that ended. Result is nil unless it completed.
type Observation struct {
	Run     int64     `json:"run"`
	Outcome Outcome   `json:"outcome"`
	Stale   bool      `json:"stale,omitempty"`
	EndedAt time.Time `json:"ended_at"`
	Result  *Result   `json:"result,omitempty"`
}

// Attempt is a run that has not ended.
type Attempt struct {
	Run int64 `json:"run"`
	// Position is the newest change the run can have seen.
	Position int64 `json:"position"`
}

// Subscriber is one subscription's claim on a runner.
type Subscriber struct {
	// After is the last run started before the subscription; none up to it
	// answers the subscription.
	After     int64 `json:"after"`
	Used      int   `json:"used"`
	Allowance int   `json:"allowance"`
	// Seen is the newest run the subscription was evaluated against.
	Seen int64 `json:"seen,omitempty"`
}

// Runner holds the state of one command, shared by every subscription that
// names it with the same folder, inputs and grants. It is not safe for
// concurrent use. Its fields are what is stored.
type Runner struct {
	Runs int64 `json:"runs"`
	// Position counts the changes to what the command depends on.
	Position int64    `json:"position"`
	Active   *Attempt `json:"active,omitempty"`
	// Last is the newest run that ended, whatever its outcome.
	Last *Observation `json:"last,omitempty"`
	// Baseline is the newest completed run that no change overtook. Only it
	// answers a subscription.
	Baseline *Observation `json:"baseline,omitempty"`

	Wanted         bool                  `json:"wanted,omitempty"`
	StepsLeft      int                   `json:"steps_left,omitempty"`
	StaleRuns      int                   `json:"stale_runs,omitempty"`
	ResourceLimits int                   `json:"resource_limits,omitempty"`
	Subscribers    map[string]Subscriber `json:"subscribers"`
}

// Subscribe adds a subscription and asks for a run that starts after it.
func (r *Runner) Subscribe(id string, allowance int) {
	if r.Subscribers == nil {
		r.Subscribers = map[string]Subscriber{}
	}
	r.Subscribers[id] = Subscriber{After: r.Runs, Allowance: allowance}
	r.Wanted = true
}

// Unsubscribe removes a subscription and reports whether none is left. The
// caller then stops an active run and drops the runner.
func (r *Runner) Unsubscribe(id string) (idle bool) {
	delete(r.Subscribers, id)
	return len(r.Subscribers) == 0
}

// Changed notes that something the command depends on changed. Any number of
// changes before the next run asks for one run.
func (r *Runner) Changed() {
	r.Position++
	r.Wanted = true
}

// Step reports whether a run starts now. The caller must then run the command
// and report its end.
func (r *Runner) Step() bool {
	if r.Active != nil || !r.Wanted || len(r.Subscribers) == 0 {
		return false
	}
	if r.StepsLeft > 1 {
		r.StepsLeft--
		return false
	}
	r.StepsLeft, r.Wanted = 0, false
	r.Runs++
	r.Active = &Attempt{Run: r.Runs, Position: r.Position}
	for id, subscriber := range r.Subscribers {
		subscriber.Used++
		r.Subscribers[id] = subscriber
	}
	return true
}

// Finish records how the active run ended and returns the subscriptions that
// end with it. Each of them is evaluated against the baseline first, so a last
// run that answers one is still delivered.
//
// The caller follows what the run read before it calls Finish, and reports
// with Changed whatever is no longer as the run read it.
func (r *Runner) Finish(outcome Outcome, result *Result, at time.Time) map[string]EndReason {
	if r.Active == nil {
		return nil
	}
	run := *r.Active
	r.Active = nil
	seen := &Observation{Run: run.Run, Outcome: outcome, EndedAt: at}
	r.Last = seen
	switch outcome {
	case OutcomeCompleted:
		seen.Result = result
		seen.Stale = r.Position != run.Position
		r.ResourceLimits = 0
		if !seen.Stale {
			r.Baseline, r.StaleRuns = seen, 0
			break
		}
		if r.StaleRuns == len(staleRetrySteps) {
			return r.endAll(EndUnsettledInputs)
		}
		r.StepsLeft = staleRetrySteps[r.StaleRuns]
		r.StaleRuns++
	case OutcomeResourceLimit:
		r.ResourceLimits++
		if r.ResourceLimits == maxResourceLimits {
			return r.endAll(EndResourceLimit)
		}
		// Without an answer yet, no change would ask for the next run.
		r.Wanted = r.Wanted || r.anyUnanswered()
	case OutcomeCeiling:
		return r.endAll(EndCeilingExceeded)
	case OutcomeHostError:
		return r.endAll(EndHostError)
	case OutcomeAuthorityLost:
		return r.endAll(EndAuthorityLost)
	case OutcomeCanceled, OutcomeIncomplete:
		r.Wanted = true
	case OutcomeRefused:
		// Only a change can make the host decide otherwise.
	}
	return r.endExhausted()
}

// Restore ends a run that was active when the host stopped.
func (r *Runner) Restore(at time.Time) map[string]EndReason {
	return r.Finish(OutcomeIncomplete, nil, at)
}

// Answers returns the run that answers a subscription, or nil while none does.
func (r *Runner) Answers(id string) *Observation {
	subscriber, ok := r.Subscribers[id]
	if !ok || r.Baseline == nil || r.Baseline.Run <= subscriber.After {
		return nil
	}
	return r.Baseline
}

// clone returns a copy that later calls do not change. Observations are never
// changed once they are recorded.
func (r *Runner) clone() Runner {
	out := *r
	out.Subscribers = maps.Clone(r.Subscribers)
	if r.Active != nil {
		active := *r.Active
		out.Active = &active
	}
	return out
}

func (r *Runner) anyUnanswered() bool {
	return slices.ContainsFunc(slices.Collect(maps.Keys(r.Subscribers)), func(id string) bool { return r.Answers(id) == nil })
}

func (r *Runner) endAll(reason EndReason) map[string]EndReason {
	r.Wanted = false
	ended := map[string]EndReason{}
	for id := range r.Subscribers {
		ended[id] = reason
	}
	return ended
}

func (r *Runner) endExhausted() map[string]EndReason {
	ended := map[string]EndReason{}
	for id, subscriber := range r.Subscribers {
		if subscriber.Used >= subscriber.Allowance {
			ended[id] = EndRunLimit
		}
	}
	return ended
}
