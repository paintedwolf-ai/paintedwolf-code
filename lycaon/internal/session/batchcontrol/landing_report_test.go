package batchcontrol

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// landingLedger is a chat's workers, whose generation rises with a landing.
type landingLedger struct {
	workeroutcomes.CycleLedger
	generation int64
}

func (l *landingLedger) ParentGeneration(context.Context, string) (int64, error) {
	return l.generation, nil
}

func (*landingLedger) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, nil
}

type queuedReminder struct{ queued []anchor.Envelope }

func (q *queuedReminder) Emit(_ context.Context, _ string, _ anchor.ID, env anchor.Envelope) {
	q.queued = append(q.queued, env)
}

// due is how many reminders a turn that opens now shows.
func (q *queuedReminder) due() int {
	due := 0
	for _, env := range q.queued {
		if env.Observation == nil || !env.Observation.Observed() {
			due++
		}
	}
	return due
}

// The reminder to try and report landed work is shown until an answer has been
// given that knew of the landing.
func TestALandingIsRemindedOfUntilAnAnswerKnewOfIt(t *testing.T) {
	const (
		request = "request"
		land    = "land"
		answer  = "answer"
		settle  = "settle"
	)
	for name, tc := range map[string]struct {
		steps []string
		want  int
	}{
		"reported in the turn that landed it":   {[]string{request, land, request, answer, settle}, 0},
		"reminder queued before the report":     {[]string{request, land, settle, request, answer}, 0},
		"landed while the answer was written":   {[]string{request, land, answer, settle}, 1},
		"landed between turns":                  {[]string{request, answer, land, settle}, 1},
		"the turn ended without an answer":      {[]string{request, land, request, settle}, 1},
		"a second landing after the report":     {[]string{request, land, request, answer, settle, land, settle}, 1},
		"a second landing reported in its turn": {[]string{request, land, request, answer, settle, request, land, request, answer, settle}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := &reconcileFixture{t: t}
			workers, reminders := &landingLedger{}, &queuedReminder{}
			s := New(f, f, f, f, reminders)
			s.SetWorkflow(f)
			s.SetProgress(completedProgress{})
			s.SetLoop(f)
			s.SetWorkers(workers)
			for _, step := range tc.steps {
				switch step {
				case request:
					s.RequestStarts(t.Context(), "session")
				case land:
					workers.generation++
				case answer:
					s.AnswerCommitted("session")
				case settle:
					f.state = surface.ImplementSessionState{BatchSeq: 7, BatchPhase: batch.PhaseIntegrate, WorkerGeneration: workers.generation}
					s.Reconcile(t.Context(), "session")
				}
			}
			if got := reminders.due(); got != tc.want {
				t.Fatalf("%d reminders due, want %d", got, tc.want)
			}
		})
	}
}
