package workerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type coordinationDeniedRecord struct {
	ActiveRuleKey       string `json:"active_rule_key,omitempty"`
	PendingOccurrence   string `json:"pending_occurrence,omitempty"`
	PendingRuleName     string `json:"pending_rule_name,omitempty"`
	PendingRuleScope    string `json:"pending_rule_scope,omitempty"`
	Presented           bool   `json:"presented,omitempty"`
	PresentedBaselineID string `json:"presented_baseline_id,omitempty"`
	DeliveredOccurrence string `json:"delivered_occurrence,omitempty"`
	DeliveredResponseID string `json:"delivered_response_id,omitempty"`
}

type dirtyCoordinationObservation struct {
	ruleKey      string
	occurrenceID string
	ruleName     string
	ruleScope    string
}

type dirtyCoordinationAck struct {
	occurrenceID string
	responseID   string
}

const coordinationDeniedMetaPrefix = "coordination_denied_notice:"

// CoordinationDeniedTracker tracks observed coordination-records deny
// transitions per coordinator session with a durable occurrence identity,
// reconciles against committed assistant responses, and retries failed
// persistence independently of prompt presentation.
type CoordinationDeniedTracker struct {
	DB              *db.Store
	Reader          Reader
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID, tool string) (*workeradmission.CoordinationRuleDenial, error)
	// LatestAssistantMessageID overrides the committed-response lookup used to
	// reconcile failed delivery acknowledgments. When nil and DB is set, the
	// tracker reads directly from the durable messages table.
	LatestAssistantMessageID func(ctx context.Context, sessionID string) (string, error)

	mu                sync.Mutex
	bySess            map[string]*coordinationDeniedRecord
	dirtyObservations map[string]dirtyCoordinationObservation
	dirtyAcks         map[string]dirtyCoordinationAck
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
	if st.ActiveRuleKey == "" && st.PendingOccurrence == "" && st.DeliveredOccurrence == "" {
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

func (t *CoordinationDeniedTracker) latestAssistantID(ctx context.Context, sessionID string) (string, error) {
	if t.LatestAssistantMessageID != nil {
		return t.LatestAssistantMessageID(ctx, sessionID)
	}
	if t.DB == nil {
		return "", nil
	}
	var id string
	err := t.DB.QueryRowContext(ctx, `
		SELECT m.id
		FROM messages m
		JOIN session_entries e ON e.id = m.entry_id
		WHERE m.session_id = ? AND m.role = 'assistant'
		ORDER BY e.ord DESC
		LIMIT 1`,
		sessionID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func denialKey(ruleName, ruleScope string) string {
	return strings.TrimSpace(ruleName) + "|" + strings.TrimSpace(ruleScope)
}

func (t *CoordinationDeniedTracker) queueDirtyObservationLocked(sessionID string, obs dirtyCoordinationObservation) {
	if t.dirtyObservations == nil {
		t.dirtyObservations = map[string]dirtyCoordinationObservation{}
	}
	t.dirtyObservations[sessionID] = obs
}

func (t *CoordinationDeniedTracker) queueDirtyAckLocked(sessionID string, ack dirtyCoordinationAck) {
	if t.dirtyAcks == nil {
		t.dirtyAcks = map[string]dirtyCoordinationAck{}
	}
	t.dirtyAcks[sessionID] = ack
}

func applyObservation(st *coordinationDeniedRecord, obs dirtyCoordinationObservation) bool {
	if st.ActiveRuleKey == obs.ruleKey && (st.PendingOccurrence != "" || st.DeliveredOccurrence != "") {
		return false
	}
	if st.PendingOccurrence != "" && st.PendingRuleName == obs.ruleName && st.PendingRuleScope == obs.ruleScope {
		return false
	}
	st.ActiveRuleKey = obs.ruleKey
	st.PendingOccurrence = obs.occurrenceID
	st.PendingRuleName = obs.ruleName
	st.PendingRuleScope = obs.ruleScope
	st.Presented = false
	st.PresentedBaselineID = ""
	return true
}

func applyAck(st *coordinationDeniedRecord, ack dirtyCoordinationAck) {
	st.DeliveredOccurrence = ack.occurrenceID
	if ack.responseID != "" {
		st.DeliveredResponseID = ack.responseID
	}
	if st.PendingOccurrence == ack.occurrenceID {
		st.PendingOccurrence = ""
		st.PendingRuleName = ""
		st.PendingRuleScope = ""
		st.Presented = false
		st.PresentedBaselineID = ""
	}
}

func (t *CoordinationDeniedTracker) flushSessionLocked(ctx context.Context, sessionID string) error {
	obs, hasObs := t.dirtyObservations[sessionID]
	ack, hasAck := t.dirtyAcks[sessionID]
	if !hasObs && !hasAck {
		return nil
	}
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	if hasObs {
		applyObservation(st, obs)
	}
	if hasAck {
		applyAck(st, ack)
	}
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		return err
	}
	delete(t.dirtyObservations, sessionID)
	delete(t.dirtyAcks, sessionID)
	return nil
}

// FlushPending retries any unpersisted denial observations or delivery
// acknowledgments independently of prompt presentation.
func (t *CoordinationDeniedTracker) FlushPending(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[string]bool{}
	var errs []error
	for sid := range t.dirtyObservations {
		seen[sid] = true
	}
	for sid := range t.dirtyAcks {
		seen[sid] = true
	}
	for sid := range seen {
		if err := t.flushSessionLocked(ctx, sid); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ForgetSession removes persisted and in-memory coordination-denied state when
// a coordinator session is deleted or disposed.
func (t *CoordinationDeniedTracker) ForgetSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.bySess, sessionID)
	delete(t.dirtyObservations, sessionID)
	delete(t.dirtyAcks, sessionID)
	if t.DB == nil {
		return nil
	}
	_, err := t.DB.ExecContext(ctx, `DELETE FROM store_meta WHERE key = ?`, coordinationDeniedMetaPrefix+sessionID)
	return err
}

// RecordObservedDenial preserves an observed denial transition for sessionID
// so the coordinator is told on its next turn even if open workers finish and
// close beforehand. Persistence failures are retained for independent retry.
func (t *CoordinationDeniedTracker) RecordObservedDenial(sessionID string, denial workeradmission.CoordinationRuleDenial) {
	if err := t.recordObservedDenial(context.Background(), sessionID, denial); err != nil {
		slog.Warn("persist coordination denied transition (queued for retry)", "session_id", sessionID, "error", err)
	}
}

func (t *CoordinationDeniedTracker) recordObservedDenial(ctx context.Context, sessionID string, denial workeradmission.CoordinationRuleDenial) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return nil
	}
	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	ruleKey := denialKey(ruleName, ruleScope)

	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.flushSessionLocked(ctx, sessionID)

	obs := dirtyCoordinationObservation{
		ruleKey:      ruleKey,
		occurrenceID: uuid.NewString(),
		ruleName:     ruleName,
		ruleScope:    ruleScope,
	}
	if prev, ok := t.dirtyObservations[sessionID]; ok && prev.ruleKey == ruleKey {
		obs.occurrenceID = prev.occurrenceID
	}

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		t.queueDirtyObservationLocked(sessionID, obs)
		return err
	}
	if !applyObservation(st, obs) {
		return nil
	}
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		t.queueDirtyObservationLocked(sessionID, obs)
		return err
	}
	delete(t.dirtyObservations, sessionID)
	return nil
}

// ObserveDenial checks whether a deny rule is currently active while
// coordinator sessionID has open workers, and persists the transition if so.
// Call this at worker round settlement or completion so a denial observed
// before workers close is preserved through settlement and restarts.
func (t *CoordinationDeniedTracker) ObserveDenial(ctx context.Context, projectID, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || t.CheckRuleDenial == nil || sessionID == "" {
		return nil
	}
	_ = t.FlushPending(ctx)

	denial, err := t.CheckRuleDenial(ctx, projectID, sessionID, sessionID, "task")
	if err != nil {
		return err
	}
	if denial == nil {
		// Record intervening allow when no pending occurrence awaits delivery so
		// a subsequent re-denial under the same rule mints a new occurrence.
		t.mu.Lock()
		defer t.mu.Unlock()
		st, lErr := t.loadStateLocked(ctx, sessionID)
		if lErr == nil && st.PendingOccurrence == "" && st.ActiveRuleKey != "" {
			st.ActiveRuleKey = ""
			_ = t.saveStateLocked(ctx, sessionID, st)
		}
		return nil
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
// the next request. It reconciles any unacknowledged presentation against
// committed assistant responses, delivers at most once per durable occurrence,
// and replays only if the prior request failed before a response committed.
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
	latestAssistant, err := t.latestAssistantID(ctx, sessionID)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.flushSessionLocked(ctx, sessionID)

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}
	if obs, hasObs := t.dirtyObservations[sessionID]; hasObs {
		applyObservation(st, obs)
	}
	if ack, hasAck := t.dirtyAcks[sessionID]; hasAck {
		applyAck(st, ack)
	}

	// Reconcile against committed delivery evidence: if this occurrence was
	// presented before a committed assistant response, mark it delivered without
	// presenting a duplicate even if CommitCoordinationDenied failed or the
	// process restarted.
	if st.PendingOccurrence != "" && st.Presented && latestAssistant != "" && latestAssistant != st.PresentedBaselineID {
		ack := dirtyCoordinationAck{occurrenceID: st.PendingOccurrence, responseID: latestAssistant}
		applyAck(st, ack)
		if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
			t.queueDirtyAckLocked(sessionID, ack)
		} else {
			delete(t.dirtyAcks, sessionID)
		}
	}

	if denial == nil {
		if st.PendingOccurrence == "" {
			if st.ActiveRuleKey != "" {
				st.ActiveRuleKey = ""
				if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
					return inject.CoordinationDeniedNotice{}, "", false, err
				}
			}
			return inject.CoordinationDeniedNotice{}, "", false, nil
		}
		st.Presented = true
		st.PresentedBaselineID = latestAssistant
		if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
			return inject.CoordinationDeniedNotice{}, "", false, err
		}
		return inject.CoordinationDeniedNotice{
			RuleName:       st.PendingRuleName,
			RuleScope:      st.PendingRuleScope,
			RunningWorkers: running,
			OpenWorkers:    open,
		}, st.PendingOccurrence, true, nil
	}

	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	ruleKey := denialKey(ruleName, ruleScope)
	if st.ActiveRuleKey == ruleKey && st.PendingOccurrence == "" {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	if st.PendingOccurrence == "" {
		if running == 0 && open == 0 {
			return inject.CoordinationDeniedNotice{}, "", false, nil
		}
		st.ActiveRuleKey = ruleKey
		st.PendingOccurrence = uuid.NewString()
		st.PendingRuleName = ruleName
		st.PendingRuleScope = ruleScope
	}
	st.Presented = true
	st.PresentedBaselineID = latestAssistant
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}
	return inject.CoordinationDeniedNotice{
		RuleName:       st.PendingRuleName,
		RuleScope:      st.PendingRuleScope,
		RunningWorkers: running,
		OpenWorkers:    open,
	}, st.PendingOccurrence, true, nil
}

// CommitCoordinationDenied marks occurrenceID as delivered for responseID after
// a successful coordinator response. Persistence failures are retained for
// independent retry so the occurrence is never presented again.
func (t *CoordinationDeniedTracker) CommitCoordinationDenied(ctx context.Context, sessionID, occurrenceID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	occurrenceID = strings.TrimSpace(occurrenceID)
	responseID = strings.TrimSpace(responseID)
	if t == nil || sessionID == "" || occurrenceID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ack := dirtyCoordinationAck{occurrenceID: occurrenceID, responseID: responseID}
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		t.queueDirtyAckLocked(sessionID, ack)
		return err
	}
	if obs, hasObs := t.dirtyObservations[sessionID]; hasObs {
		applyObservation(st, obs)
	}
	applyAck(st, ack)
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		t.queueDirtyAckLocked(sessionID, ack)
		return err
	}
	delete(t.dirtyObservations, sessionID)
	delete(t.dirtyAcks, sessionID)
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
		// Only actively running rounds count as running: queued (pending),
		// parked (waiting), and held jobs must not inflate RunningWorkers.
		if snap.View.State == workerstate.Working && snap.Facts.Latest != nil && !snap.Facts.Latest.Parked && !snap.Facts.Latest.Queued {
			running++
		}
	}
	return running, open, nil
}
