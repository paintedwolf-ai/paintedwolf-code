package workerops

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type coordinationDeniedRecord struct {
	pendingRuleName  string
	pendingRuleScope string
	deliveredKey     string
}

// CoordinationDeniedTracker tracks observed coordination-records deny
// transitions per coordinator session and delivers the host notice once on the
// next successful coordinator turn, using authoritative worker state counts.
type CoordinationDeniedTracker struct {
	Reader          Reader
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID, tool string) (*workeradmission.CoordinationRuleDenial, error)

	mu     sync.Mutex
	bySess map[string]*coordinationDeniedRecord
}

func (t *CoordinationDeniedTracker) stateLocked(sessionID string) *coordinationDeniedRecord {
	if t.bySess == nil {
		t.bySess = map[string]*coordinationDeniedRecord{}
	}
	st, ok := t.bySess[sessionID]
	if !ok {
		st = &coordinationDeniedRecord{}
		t.bySess[sessionID] = st
	}
	return st
}

func denialKey(ruleName, ruleScope string) string {
	return strings.TrimSpace(ruleName) + "|" + strings.TrimSpace(ruleScope)
}

// RecordObservedDenial preserves an observed denial transition for sessionID
// so the coordinator is told on its next turn even if open workers finish and
// close beforehand.
func (t *CoordinationDeniedTracker) RecordObservedDenial(sessionID string, denial workeradmission.CoordinationRuleDenial) {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return
	}
	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	key := denialKey(ruleName, ruleScope)

	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(sessionID)
	if st.deliveredKey == key {
		return
	}
	st.pendingRuleName = ruleName
	st.pendingRuleScope = ruleScope
}

// ObserveDenial checks whether a deny rule is currently active while
// coordinator sessionID has open workers, and records the transition if so.
// Call this at worker round settlement or completion so a denial observed
// before workers close is preserved through settlement.
func (t *CoordinationDeniedTracker) ObserveDenial(ctx context.Context, projectID, sessionID string) error {
	if t == nil || t.CheckRuleDenial == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	denial, err := t.CheckRuleDenial(ctx, projectID, sessionID, sessionID, "task")
	if err != nil || denial == nil {
		return err
	}
	running, open, err := t.authoritativeCounts(ctx, sessionID)
	if err != nil {
		return err
	}
	if running > 0 || open > 0 {
		t.RecordObservedDenial(sessionID, *denial)
	}
	return nil
}

// PrepareCoordinationDenied prepares the coordinator's typed host notice for
// the next request. It delivers at most once per active denial episode and
// replays if the prior request failed before CommitCoordinationDenied ran.
func (t *CoordinationDeniedTracker) PrepareCoordinationDenied(ctx context.Context, sess *api.Session) (inject.CoordinationDeniedNotice, string, bool, error) {
	if t == nil || sess == nil || sess.IsWorkerChild() || t.CheckRuleDenial == nil {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	sessionID := strings.TrimSpace(sess.ID)
	if sessionID == "" {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}

	denial, err := t.CheckRuleDenial(ctx, sess.ProjectID, sessionID, sessionID, "task")
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}
	running, open, err := t.authoritativeCounts(ctx, sessionID)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(sessionID)

	if denial == nil {
		// If a denial was observed earlier while workers were open and has not
		// yet been delivered, still deliver that observed transition once;
		// otherwise clear the episode so a future denial will notify again.
		if st.pendingRuleName == "" {
			st.deliveredKey = ""
			return inject.CoordinationDeniedNotice{}, "", false, nil
		}
		key := denialKey(st.pendingRuleName, st.pendingRuleScope)
		if st.deliveredKey == key {
			st.pendingRuleName = ""
			st.pendingRuleScope = ""
			st.deliveredKey = ""
			return inject.CoordinationDeniedNotice{}, "", false, nil
		}
		return inject.CoordinationDeniedNotice{
			RuleName:       st.pendingRuleName,
			RuleScope:      st.pendingRuleScope,
			RunningWorkers: running,
			OpenWorkers:    open,
		}, key, true, nil
	}

	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	key := denialKey(ruleName, ruleScope)
	if st.deliveredKey == key {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	if running == 0 && open == 0 && st.pendingRuleName == "" {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	st.pendingRuleName = ruleName
	st.pendingRuleScope = ruleScope
	return inject.CoordinationDeniedNotice{
		RuleName:       ruleName,
		RuleScope:      ruleScope,
		RunningWorkers: running,
		OpenWorkers:    open,
	}, key, true, nil
}

// CommitCoordinationDenied marks deliveryKey as delivered after a successful
// coordinator response so the notice is not repeated on subsequent turns.
func (t *CoordinationDeniedTracker) CommitCoordinationDenied(_ context.Context, sessionID, deliveryKey string) error {
	sessionID = strings.TrimSpace(sessionID)
	deliveryKey = strings.TrimSpace(deliveryKey)
	if t == nil || sessionID == "" || deliveryKey == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.stateLocked(sessionID)
	st.deliveredKey = deliveryKey
	if denialKey(st.pendingRuleName, st.pendingRuleScope) == deliveryKey {
		st.pendingRuleName = ""
		st.pendingRuleScope = ""
	}
	return nil
}

func (t *CoordinationDeniedTracker) authoritativeCounts(ctx context.Context, sessionID string) (running, open int, err error) {
	if t.Reader.Records == nil {
		return 0, 0, nil
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	workers, err := t.Reader.Records.Workers(ctx, actor)
	if err != nil {
		return 0, 0, err
	}
	for _, w := range workers {
		snap, rErr := t.Reader.Read(ctx, actor, w)
		if rErr != nil {
			return 0, 0, rErr
		}
		if snap.View.State != workerstate.Closed {
			open++
		}
		if snap.View.State == workerstate.Working {
			running++
		}
	}
	return running, open, nil
}
