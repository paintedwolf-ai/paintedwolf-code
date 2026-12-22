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

var (
	// ErrCoordinationRequestMismatch reports an acknowledgment whose request ID
	// was not bound to the named denial occurrence.
	ErrCoordinationRequestMismatch = errors.New("coordination denied request does not match occurrence")
	// ErrCoordinationResponseNotCommitted reports an acknowledgment whose
	// response ID is not a committed assistant message for the session.
	ErrCoordinationResponseNotCommitted = errors.New("coordination denied response is not committed")
)

// CoordinationDeniedOccurrence is one durable observed denial transition.
type CoordinationDeniedOccurrence struct {
	ID        string `json:"id"`
	RuleName  string `json:"rule_name"`
	RuleScope string `json:"rule_scope,omitempty"`
	RuleKey   string `json:"rule_key"`
}

// CoordinationDeniedDeliveryRecord records one committed occurrence delivery.
type CoordinationDeniedDeliveryRecord struct {
	OccurrenceID string `json:"occurrence_id"`
	RequestID    string `json:"request_id"`
	ResponseID   string `json:"response_id"`
	RuleKey      string `json:"rule_key,omitempty"`
}

// CoordinationDeniedSnapshot exposes typed state for verification and diagnostics.
type CoordinationDeniedSnapshot struct {
	ActiveRuleKey string
	Pending       []CoordinationDeniedOccurrence
	BoundRequests map[string]string
	Delivered     []CoordinationDeniedDeliveryRecord
}

type coordinationDeniedRecord struct {
	ActiveRuleKey string                             `json:"active_rule_key,omitempty"`
	Pending       []CoordinationDeniedOccurrence     `json:"pending,omitempty"`
	BoundRequests map[string]string                  `json:"bound_requests,omitempty"`
	Delivered     []CoordinationDeniedDeliveryRecord `json:"delivered,omitempty"`
}

const (
	coordinationDeniedMetaPrefix = "coordination_denied_notice:"
	maxDeliveredHistory          = 32
)

// CoordinationDeniedTracker tracks ordered coordination-records deny transitions
// per coordinator session, binds each occurrence to the delivered request that
// carried its rendered block, reconciles idempotently against the matching
// committed response, and spools failed persistence durably for restart-safe retry.
type CoordinationDeniedTracker struct {
	DB              *db.Store
	SpoolDir        string
	Reader          Reader
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID, tool string) (*workeradmission.CoordinationRuleDenial, error)

	mu          sync.Mutex
	bySess      map[string]*coordinationDeniedRecord
	dirtyEvents []coordinationDeniedEvent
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
	if st.ActiveRuleKey == "" && len(st.Pending) == 0 && len(st.BoundRequests) == 0 && len(st.Delivered) == 0 {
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

func (t *CoordinationDeniedTracker) responseCommitted(ctx context.Context, sessionID, responseID string) (bool, error) {
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return false, nil
	}
	if t.DB == nil {
		return true, nil
	}
	var exists int
	err := t.DB.QueryRowContext(ctx,
		`SELECT 1 FROM messages WHERE id = ? AND session_id = ? AND role = 'assistant' LIMIT 1`,
		responseID, sessionID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

func denialKey(ruleName, ruleScope string) string {
	return strings.TrimSpace(ruleName) + "|" + strings.TrimSpace(ruleScope)
}

func applyObserveOccurrence(st *coordinationDeniedRecord, occ CoordinationDeniedOccurrence) bool {
	if st.ActiveRuleKey == occ.RuleKey {
		return false
	}
	for _, p := range st.Pending {
		if p.ID == occ.ID {
			st.ActiveRuleKey = occ.RuleKey
			return false
		}
	}
	st.ActiveRuleKey = occ.RuleKey
	st.Pending = append(st.Pending, occ)
	return true
}

func applyCommittedAck(st *coordinationDeniedRecord, occurrenceID, requestID, responseID string) bool {
	for _, d := range st.Delivered {
		if d.OccurrenceID == occurrenceID && d.RequestID == requestID && d.ResponseID == responseID {
			return true
		}
	}
	if st.BoundRequests == nil || st.BoundRequests[requestID] != occurrenceID {
		return false
	}
	var ruleKey string
	kept := st.Pending[:0]
	for _, p := range st.Pending {
		if p.ID == occurrenceID {
			ruleKey = p.RuleKey
			continue
		}
		kept = append(kept, p)
	}
	st.Pending = kept
	for req, occ := range st.BoundRequests {
		if occ == occurrenceID {
			delete(st.BoundRequests, req)
		}
	}
	st.Delivered = append(st.Delivered, CoordinationDeniedDeliveryRecord{
		OccurrenceID: occurrenceID,
		RequestID:    requestID,
		ResponseID:   responseID,
		RuleKey:      ruleKey,
	})
	if len(st.Delivered) > maxDeliveredHistory {
		st.Delivered = st.Delivered[len(st.Delivered)-maxDeliveredHistory:]
	}
	return true
}

// FlushPending replays any spooled transitions into store_meta independently of
// prompt presentation. Safe to call after a process restart.
func (t *CoordinationDeniedTracker) FlushPending(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.replayEventsLocked(ctx)
}

// Snapshot returns the session's typed coordination-denied delivery state.
func (t *CoordinationDeniedTracker) Snapshot(ctx context.Context, sessionID string) (CoordinationDeniedSnapshot, error) {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return CoordinationDeniedSnapshot{}, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return CoordinationDeniedSnapshot{}, err
	}
	bound := make(map[string]string, len(st.BoundRequests))
	for k, v := range st.BoundRequests {
		bound[k] = v
	}
	return CoordinationDeniedSnapshot{
		ActiveRuleKey: st.ActiveRuleKey,
		Pending:       append([]CoordinationDeniedOccurrence(nil), st.Pending...),
		BoundRequests: bound,
		Delivered:     append([]CoordinationDeniedDeliveryRecord(nil), st.Delivered...),
	}, nil
}

// ForgetSession removes persisted store_meta state, spooled events, and
// in-memory state when a coordinator session is deleted or disposed.
func (t *CoordinationDeniedTracker) ForgetSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.bySess, sessionID)
	if events, err := t.loadSpoolLocked(); err == nil && len(events) > 0 {
		var kept []coordinationDeniedEvent
		for _, ev := range events {
			if ev.SessionID != sessionID {
				kept = append(kept, ev)
			}
		}
		_ = t.rewriteSpoolLocked(kept)
	}
	if t.DB == nil {
		return nil
	}
	_, err := t.DB.ExecContext(ctx, `DELETE FROM store_meta WHERE key = ?`, coordinationDeniedMetaPrefix+sessionID)
	return err
}

// RecordObservedDenial preserves an observed denial transition for sessionID,
// spooling durably if store_meta persistence fails.
func (t *CoordinationDeniedTracker) RecordObservedDenial(sessionID string, denial workeradmission.CoordinationRuleDenial) {
	if err := t.recordObservedDenial(context.Background(), sessionID, denial); err != nil {
		slog.Warn("persist coordination denied transition (spooled for retry)", "session_id", sessionID, "error", err)
	}
}

func (t *CoordinationDeniedTracker) recordObservedDenial(ctx context.Context, sessionID string, denial workeradmission.CoordinationRuleDenial) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return nil
	}
	ruleName := denial.RuleName()
	ruleScope := strings.TrimSpace(denial.Scope)
	occ := CoordinationDeniedOccurrence{
		ID:        uuid.NewString(),
		RuleName:  ruleName,
		RuleScope: ruleScope,
		RuleKey:   denialKey(ruleName, ruleScope),
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.replayEventsLocked(ctx)

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		_ = t.appendEventLocked(coordinationDeniedEvent{
			SessionID: sessionID, Kind: transitionObserve,
			OccurrenceID: occ.ID, RuleName: occ.RuleName, RuleScope: occ.RuleScope, RuleKey: occ.RuleKey,
		})
		return err
	}
	if !applyObserveOccurrence(st, occ) {
		return nil
	}
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		_ = t.appendEventLocked(coordinationDeniedEvent{
			SessionID: sessionID, Kind: transitionObserve,
			OccurrenceID: occ.ID, RuleName: occ.RuleName, RuleScope: occ.RuleScope, RuleKey: occ.RuleKey,
		})
		return err
	}
	return nil
}

// ObserveDenial records an active denial transition while workers are open, or
// records an intervening allow (clearing ActiveRuleKey even while earlier
// occurrences remain pending) so a subsequent re-denial mints a new occurrence.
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
		t.mu.Lock()
		defer t.mu.Unlock()
		st, lErr := t.loadStateLocked(ctx, sessionID)
		if lErr != nil {
			_ = t.appendEventLocked(coordinationDeniedEvent{SessionID: sessionID, Kind: transitionAllow})
			return lErr
		}
		if st.ActiveRuleKey == "" {
			return nil
		}
		st.ActiveRuleKey = ""
		if sErr := t.saveStateLocked(ctx, sessionID, st); sErr != nil {
			_ = t.appendEventLocked(coordinationDeniedEvent{SessionID: sessionID, Kind: transitionAllow})
			return sErr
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

// PrepareCoordinationDenied prepares the next undelivered occurrence without
// assuming the notice block was rendered or delivered. Request membership is
// recorded only when BindCoordinationDeniedRequest is called after rendering.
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
	_ = t.replayEventsLocked(ctx)

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}

	if denial == nil {
		if st.ActiveRuleKey != "" {
			st.ActiveRuleKey = ""
			if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
				_ = t.appendEventLocked(coordinationDeniedEvent{SessionID: sessionID, Kind: transitionAllow})
				return inject.CoordinationDeniedNotice{}, "", false, err
			}
		}
	} else {
		ruleName := denial.RuleName()
		ruleScope := strings.TrimSpace(denial.Scope)
		ruleKey := denialKey(ruleName, ruleScope)
		if st.ActiveRuleKey != ruleKey && (running > 0 || open > 0) {
			occ := CoordinationDeniedOccurrence{
				ID:        uuid.NewString(),
				RuleName:  ruleName,
				RuleScope: ruleScope,
				RuleKey:   ruleKey,
			}
			if applyObserveOccurrence(st, occ) {
				if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
					_ = t.appendEventLocked(coordinationDeniedEvent{
						SessionID: sessionID, Kind: transitionObserve,
						OccurrenceID: occ.ID, RuleName: occ.RuleName, RuleScope: occ.RuleScope, RuleKey: occ.RuleKey,
					})
					return inject.CoordinationDeniedNotice{}, "", false, err
				}
			}
		}
	}

	if len(st.Pending) == 0 {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	head := st.Pending[0]
	return inject.CoordinationDeniedNotice{
		RuleName:       head.RuleName,
		RuleScope:      head.RuleScope,
		RunningWorkers: running,
		OpenWorkers:    open,
	}, head.ID, true, nil
}

// BindCoordinationDeniedRequest persists explicit membership of occurrenceID in
// delivered requestID. Must be called only after the notice block is rendered.
func (t *CoordinationDeniedTracker) BindCoordinationDeniedRequest(ctx context.Context, sessionID, occurrenceID, requestID string) error {
	sessionID = strings.TrimSpace(sessionID)
	occurrenceID = strings.TrimSpace(occurrenceID)
	requestID = strings.TrimSpace(requestID)
	if t == nil || sessionID == "" || occurrenceID == "" || requestID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.replayEventsLocked(ctx)
	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	found := false
	for _, p := range st.Pending {
		if p.ID == occurrenceID {
			found = true
			break
		}
	}
	if !found {
		return ErrCoordinationRequestMismatch
	}
	if st.BoundRequests == nil {
		st.BoundRequests = map[string]string{}
	}
	st.BoundRequests[requestID] = occurrenceID
	return t.saveStateLocked(ctx, sessionID, st)
}

// CommitCoordinationDenied acknowledges occurrenceID for the matching bound
// requestID and committed responseID. Unrelated responses and stale/mismatched
// requests are refused without consuming pending occurrences. Failed store_meta
// writes are durably spooled for restart-safe FlushPending retry.
func (t *CoordinationDeniedTracker) CommitCoordinationDenied(ctx context.Context, sessionID, occurrenceID, requestID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	occurrenceID = strings.TrimSpace(occurrenceID)
	requestID = strings.TrimSpace(requestID)
	responseID = strings.TrimSpace(responseID)
	if t == nil || sessionID == "" || occurrenceID == "" || requestID == "" {
		return nil
	}
	committed, err := t.responseCommitted(ctx, sessionID, responseID)
	if err != nil {
		return err
	}
	if !committed {
		return ErrCoordinationResponseNotCommitted
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.replayEventsLocked(ctx)

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		_ = t.appendEventLocked(coordinationDeniedEvent{
			SessionID: sessionID, Kind: transitionAck,
			OccurrenceID: occurrenceID, RequestID: requestID, ResponseID: responseID,
		})
		return err
	}
	if !applyCommittedAck(st, occurrenceID, requestID, responseID) {
		return ErrCoordinationRequestMismatch
	}
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		_ = t.appendEventLocked(coordinationDeniedEvent{
			SessionID: sessionID, Kind: transitionAck,
			OccurrenceID: occurrenceID, RequestID: requestID, ResponseID: responseID,
		})
		return err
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
		// Only actively running rounds count as running: queued (pending),
		// parked (waiting), and held jobs must not inflate RunningWorkers.
		if snap.View.State == workerstate.Working && snap.Facts.Latest != nil && !snap.Facts.Latest.Parked && !snap.Facts.Latest.Queued {
			running++
		}
	}
	return running, open, nil
}
