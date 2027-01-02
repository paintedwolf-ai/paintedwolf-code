package loopwake

import (
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	defaultCoordinatorWaitInterval = 2 * time.Minute
	// defaultWorkflowObligationInterval paces unmet workflow obligations.
	defaultWorkflowObligationInterval = 2 * time.Minute
)

type sessionSleep struct {
	mu               sync.Mutex
	armed            bool
	untilComplete    bool
	until            time.Time
	interruptedUntil time.Time
	reason           string
	timer            *time.Timer
	timerDone        chan struct{}
	timerGeneration  uint64
	waitThisTurn     bool
	waitTriggers     []WaitTrigger
	conditions       []awaitstore.Condition
	processHandles   []string
	workerHandles    []string
	watchHandles     []string
	// refusalHandles are commands whose refusal ends the sleep though their
	// exit reaches it through a watch.
	refusalHandles []string
	// mover identifies who may end the sleep.
	mover SleepMover
	// caller is the tool call that parked the session, if one did.
	caller waitCaller
	// Structured hold metadata (body-free).
	holdKind       SleepHoldKind
	origin         TurnOrigin
	trigger        string
	leaseID        string
	turnID         string
	observedGen    int64
	hasObservedGen bool
	// brokenArm is the hold a wake just broke. A skipped wake re-arms it until
	// a turn starts; that turn's settlement then decides the next hold.
	brokenArm sleepArm
	// explicitlyStopped fences late worker wakes after an explicit user stop
	// until a new user turn interrupts/resumes the session.
	explicitlyStopped bool
	// activityID is non-empty exactly while an awaiting_wake lease is open.
	activityID        string
	activityStartedAt time.Time
	activityDelivery  api.WaitDeliveryState
}
type UserTurnContinuation uint8

const (
	// UserTurnSettled means no host continuation remains.
	UserTurnSettled UserTurnContinuation = iota
	// UserTurnContinues keeps the visible turn open.
	UserTurnContinues
	// Recheck after pending wakes drain unless a successor takes ownership.
	UserTurnSettleOnQuiescence
	// A version guard failed and no wake can own a fresh read.
	UserTurnStale
	// Recovery ended while settlement still held the prompt lock.
	UserTurnReadFailed
	// The lock owner publishes the exhausted continuation notice.
	UserTurnContinuationExhausted
	// A published blocker ends this delivery without completing the assignment.
	UserTurnReportDelivered
)

func alwaysBreaksSleep(wake anchor.ID, completingJobID string) bool {
	return strings.TrimSpace(completingJobID) != "" || anchorcatalog.HasLoopWake(string(wake), anchorcatalog.LoopWakeBreaksSleep)
}

type sleepArm struct {
	until          time.Time
	untilComplete  bool
	reason         string
	triggers       []WaitTrigger
	conditions     []awaitstore.Condition
	processHandles []string
	workerHandles  []string
	watchHandles   []string
	refusalHandles []string
	mover          SleepMover
	caller         waitCaller
	holdKind       SleepHoldKind
	origin         TurnOrigin
	trigger        string
	leaseID        string
	turnID         string
	observedGen    int64
	hasObservedGen bool
}

// waitCaller is the tool call whose park armed a sleep.
type waitCaller struct {
	tool       string
	toolCallID string
}

func (st *sessionSleep) armLocked() sleepArm {
	return sleepArm{
		until: st.until, untilComplete: st.untilComplete, reason: st.reason,
		triggers:       append([]WaitTrigger(nil), st.waitTriggers...),
		conditions:     cloneConditions(st.conditions),
		processHandles: append([]string(nil), st.processHandles...),
		workerHandles:  append([]string(nil), st.workerHandles...),
		watchHandles:   append([]string(nil), st.watchHandles...),
		refusalHandles: append([]string(nil), st.refusalHandles...),
		mover:          st.mover, caller: st.caller, holdKind: st.holdKind, origin: st.origin,
		trigger: st.trigger, leaseID: st.leaseID, turnID: st.turnID,
		observedGen: st.observedGen, hasObservedGen: st.hasObservedGen,
	}
}

func cancelSleepTimerLocked(st *sessionSleep) {
	st.timerGeneration++
	if st.timer != nil {
		if st.timer.Stop() && st.timerDone != nil {
			close(st.timerDone)
		}
		st.timer = nil
		st.timerDone = nil
	}
}
func sleepArmedLocked(st *sessionSleep, now time.Time) bool {
	if st == nil || !st.armed {
		return false
	}
	if _, hasTimer := waitTriggerSet(st.waitTriggers)[WaitTriggerTimer]; !hasTimer {
		return true
	}
	return now.Before(st.until)
}
func CapWaitDuration(requested, maxSleep time.Duration) time.Duration {
	if requested <= 0 {
		requested = DefaultWaitSeconds * time.Second
	}
	minimum := MinWaitSeconds * time.Second
	if requested < minimum {
		requested = minimum
	}
	d := requested
	if maxSleep > 0 && d > maxSleep {
		return maxSleep
	}
	return d
}
