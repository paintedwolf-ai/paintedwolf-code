package workerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type coordinationDeniedRecord struct {
	PendingRuleName  string `json:"pending_rule_name,omitempty"`
	PendingRuleScope string `json:"pending_rule_scope,omitempty"`
	DeliveredKey     string `json:"delivered_key,omitempty"`
}

const coordinationDeniedMetaPrefix = "coordination_denied_notice:"

// CoordinationDeniedTracker tracks observed coordination-records deny
// transitions per coordinator session and delivers the host notice once on the
// next successful coordinator turn, using authoritative worker state counts.
// When DB is configured, transitions and delivery keys persist in store_meta
// across restarts.
type CoordinationDeniedTracker struct {
	DB              *db.Store
	Reader          Reader
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID, tool string) (*workeradmission.CoordinationRuleDenial, error)

	mu     sync.Mutex
	bySess map[string]*coordinationDeniedRecord
}

func (t *CoordinationDeniedTracker) loadStateLocked(ctx context.Context, sessionID string) (*coordinationDeniedRecord, error) {
	if t.DB != nil {
		var raw string
		err := t.DB.QueryRowContext(ctx,
			`SELECT value FROM store_meta WHERE key = ?`,
			coordinationDeniedMetaPrefix+sessionID,
		).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return &coordinationDeniedRecord{}, nil
		}
		if err != nil {
			return nil, err
		}
		var rec coordinationDeniedRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	}
	if t.bySess == nil {
		t.bySess = map[string]*coordinationDeniedRecord{}
	}
	st, ok := t.bySess[sessionID]
	if !ok {
		st = &coordinationDeniedRecord{}
		t.bySess[sessionID] = st
	}
	return st, nil
}

func (t *CoordinationDeniedTracker) saveStateLocked(ctx context.Context, sessionID string, st *coordinationDeniedRecord) error {
	if t.DB == nil {
		return nil
	}
	key := coordinationDeniedMetaPrefix + sessionID
	if st.PendingRuleName == "" && st.PendingRuleScope == "" && st.DeliveredKey == "" {
		_, err := t.DB.ExecContext(ctx, `DELETE FROM store_meta WHERE key = ?`, key)
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = t.DB.ExecContext(ctx,
		`INSERT INTO store_meta (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, string(raw),
	)
	return err
}

func denialKey(ruleName, ruleScope string) string {
	return strings.TrimSpace(ruleName) + "|" + strings.TrimSpace(ruleScope)
}

// RecordObservedDenial preserves an observed denial transition for sessionID
// so the coordinator is told on its next turn even if open workers finish and
// close beforehand.
func (t *CoordinationDeniedTracker) RecordObservedDenial(sessionID string, denial workeradmission.CoordinationRuleDenial) {
	if err := t.recordObservedDenial(context.Background(), sessionID, denial); err != nil {
		slog.Warn("persist coordination denied transition", "session_id", sessionID, "error", err)
	}
}

func (t *CoordinationDeniedTracker) recordObservedDenial(ctx context.Context, sessionID string, denial workeradmission.CoordinationRuleDenial) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return nil
	}
	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	key := denialKey(ruleName, ruleScope)

	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	if st.DeliveredKey == key {
		return nil
	}
	st.PendingRuleName = ruleName
	st.PendingRuleScope = ruleScope
	return t.saveStateLocked(ctx, sessionID, st)
}

// ObserveDenial checks whether a deny rule is currently active while
// coordinator sessionID has open workers, and persists the transition if so.
// Call this at worker round settlement or completion so a denial observed
// before workers close is preserved through settlement and restarts.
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
		return t.recordObservedDenial(ctx, sessionID, *denial)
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
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}

	if denial == nil {
		// If a denial was observed earlier while workers were open and has not
		// yet been delivered, still deliver that observed transition once;
		// otherwise clear the episode so a future denial will notify again.
		if st.PendingRuleName == "" {
			if st.DeliveredKey != "" {
				st.DeliveredKey = ""
				if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
					return inject.CoordinationDeniedNotice{}, "", false, err
				}
			}
			return inject.CoordinationDeniedNotice{}, "", false, nil
		}
		key := denialKey(st.PendingRuleName, st.PendingRuleScope)
		if st.DeliveredKey == key {
			st.PendingRuleName = ""
			st.PendingRuleScope = ""
			st.DeliveredKey = ""
			if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
				return inject.CoordinationDeniedNotice{}, "", false, err
			}
			return inject.CoordinationDeniedNotice{}, "", false, nil
		}
		return inject.CoordinationDeniedNotice{
			RuleName:       st.PendingRuleName,
			RuleScope:      st.PendingRuleScope,
			RunningWorkers: running,
			OpenWorkers:    open,
		}, key, true, nil
	}

	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	key := denialKey(ruleName, ruleScope)
	if st.DeliveredKey == key {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	if running == 0 && open == 0 && st.PendingRuleName == "" {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	if st.PendingRuleName != ruleName || st.PendingRuleScope != ruleScope {
		st.PendingRuleName = ruleName
		st.PendingRuleScope = ruleScope
		if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
			return inject.CoordinationDeniedNotice{}, "", false, err
		}
	}
	return inject.CoordinationDeniedNotice{
		RuleName:       ruleName,
		RuleScope:      ruleScope,
		RunningWorkers: running,
		OpenWorkers:    open,
	}, key, true, nil
}

// CommitCoordinationDenied marks deliveryKey as delivered after a successful
// coordinator response so the notice is not repeated on subsequent turns.
func (t *CoordinationDeniedTracker) CommitCoordinationDenied(ctx context.Context, sessionID, deliveryKey string) error {
	sessionID = strings.TrimSpace(sessionID)
	deliveryKey = strings.TrimSpace(deliveryKey)
	if t == nil || sessionID == "" || deliveryKey == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	st.DeliveredKey = deliveryKey
	if denialKey(st.PendingRuleName, st.PendingRuleScope) == deliveryKey {
		st.PendingRuleName = ""
		st.PendingRuleScope = ""
	}
	return t.saveStateLocked(ctx, sessionID, st)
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
		// Only actively running rounds count as running: queued (pending),
		// parked (waiting), and held jobs must not inflate RunningWorkers.
		if snap.View.State == workerstate.Working && snap.Facts.Latest != nil && !snap.Facts.Latest.Parked && !snap.Facts.Latest.Queued {
			running++
		}
	}
	return running, open, nil
}
