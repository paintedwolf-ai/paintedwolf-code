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
	// dispatched request has no committed assistant response provenance.
	ErrCoordinationResponseNotCommitted = errors.New("coordination denied response is not committed")
	// ErrCoordinationResponseMismatch reports an acknowledgment whose response ID
	// does not match the committed response associated with the bound request.
	ErrCoordinationResponseMismatch = errors.New("coordination denied response does not match dispatched request")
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
// per coordinator session, binds each occurrence at final request dispatch,
// reconciles idempotently against durable request-to-response commit provenance,
// and spools failed persistence in FIFO order for restart-safe retry.
type CoordinationDeniedTracker struct {
	DB              *db.Store
	SpoolDir        string
	Reader          Reader
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID, tool string) (*workeradmission.CoordinationRuleDenial, error)

	mu             sync.Mutex
	bySess         map[string]*coordinationDeniedRecord
	inMemResponses map[string]string
	dirtyEvents    []coordinationDeniedEvent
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

func denialKey(ruleName, ruleScope string) string {
	return strings.TrimSpace(ruleName) + "|" + strings.TrimSpace(ruleScope)
}

func isDelivered(st *coordinationDeniedRecord, occurrenceID, requestID, responseID string) bool {
	for _, d := range st.Delivered {
		if d.OccurrenceID == occurrenceID && d.RequestID == requestID && d.ResponseID == responseID {
			return true
		}
	}
	return false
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
	if isDelivered(st, occurrenceID, requestID, responseID) {
		return true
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

// FlushPending replays spooled transitions and reconciles any durably committed
// request-to-response provenance independently of prompt presentation or callbacks.
func (t *CoordinationDeniedTracker) FlushPending(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	replayErr := t.replayEventsLocked(ctx)
	reconcileErr := t.reconcileAllSessionsLocked(ctx)
	return errors.Join(replayErr, reconcileErr)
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

// ForgetSession removes persisted store_meta state, response provenance keys,
// spooled events, and in-memory state when a coordinator session is deleted.
func (t *CoordinationDeniedTracker) ForgetSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if t == nil || sessionID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.bySess, sessionID)
	respPrefix := coordinationDeniedResponsePrefix + sessionID + ":"
	for k := range t.inMemResponses {
		if strings.HasPrefix(k, respPrefix) {
			delete(t.inMemResponses, k)
		}
	}
	var errs []error
	if events, err := t.loadSpoolLocked(); err != nil {
		errs = append(errs, err)
	} else if len(events) > 0 {
		var kept []coordinationDeniedEvent
		for _, ev := range events {
			if ev.SessionID != sessionID {
				kept = append(kept, ev)
			}
		}
		if rErr := t.rewriteSpoolLocked(kept); rErr != nil {
			errs = append(errs, rErr)
		}
	}
	if t.DB != nil {
		if _, err := t.DB.ExecContext(ctx, `DELETE FROM store_meta WHERE key = ?`, coordinationDeniedMetaPrefix+sessionID); err != nil {
			errs = append(errs, err)
		}
		if _, err := t.DB.ExecContext(ctx, `DELETE FROM store_meta WHERE key LIKE ?`, respPrefix+"%"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
	ev := coordinationDeniedEvent{
		SessionID: sessionID, Kind: transitionObserve,
		OccurrenceID: occ.ID, RuleName: occ.RuleName, RuleScope: occ.RuleScope, RuleKey: occ.RuleKey,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if replayErr := t.replayEventsLocked(ctx); replayErr != nil && t.hasPendingSpoolForSessionLocked(sessionID) {
		return errors.Join(replayErr, t.appendEventLocked(ev))
	}

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return errors.Join(err, t.appendEventLocked(ev))
	}
	if !applyObserveOccurrence(st, occ) {
		return nil
	}
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		return errors.Join(err, t.appendEventLocked(ev))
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

	denial, err := t.CheckRuleDenial(ctx, projectID, sessionID, sessionID, "task")
	if err != nil {
		return err
	}
	if denial == nil {
		ev := coordinationDeniedEvent{SessionID: sessionID, Kind: transitionAllow}
		t.mu.Lock()
		defer t.mu.Unlock()
		if replayErr := t.replayEventsLocked(ctx); replayErr != nil && t.hasPendingSpoolForSessionLocked(sessionID) {
			return errors.Join(replayErr, t.appendEventLocked(ev))
		}
		st, lErr := t.loadStateLocked(ctx, sessionID)
		if lErr != nil {
			return errors.Join(lErr, t.appendEventLocked(ev))
		}
		if st.ActiveRuleKey == "" {
			return nil
		}
		st.ActiveRuleKey = ""
		if sErr := t.saveStateLocked(ctx, sessionID, st); sErr != nil {
			return errors.Join(sErr, t.appendEventLocked(ev))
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
	return t.FlushPending(ctx)
}

// PrepareCoordinationDenied reconciles committed deliveries and prepares the
// next undelivered occurrence without binding a request during assembly.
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
	if replayErr := t.replayEventsLocked(ctx); replayErr != nil && t.hasPendingSpoolForSessionLocked(sessionID) {
		return inject.CoordinationDeniedNotice{}, "", false, replayErr
	}

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}
	reconciled, consumed, err := t.reconcileCommittedLocked(ctx, sessionID, st)
	if err != nil {
		return inject.CoordinationDeniedNotice{}, "", false, err
	}
	dirty := reconciled
	var fallbackEvent *coordinationDeniedEvent

	if denial == nil {
		if st.ActiveRuleKey != "" {
			st.ActiveRuleKey = ""
			dirty = true
			fallbackEvent = &coordinationDeniedEvent{SessionID: sessionID, Kind: transitionAllow}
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
				dirty = true
				fallbackEvent = &coordinationDeniedEvent{
					SessionID: sessionID, Kind: transitionObserve,
					OccurrenceID: occ.ID, RuleName: occ.RuleName, RuleScope: occ.RuleScope, RuleKey: occ.RuleKey,
				}
			}
		}
	}

	if dirty {
		if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
			if fallbackEvent != nil {
				return inject.CoordinationDeniedNotice{}, "", false, errors.Join(err, t.appendEventLocked(*fallbackEvent))
			}
			return inject.CoordinationDeniedNotice{}, "", false, err
		}
		t.deleteResponseProvenanceKeysLocked(ctx, consumed)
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
// dispatched requestID. Must be called at final request dispatch.
func (t *CoordinationDeniedTracker) BindCoordinationDeniedRequest(ctx context.Context, sessionID, occurrenceID, requestID string) error {
	sessionID = strings.TrimSpace(sessionID)
	occurrenceID = strings.TrimSpace(occurrenceID)
	requestID = strings.TrimSpace(requestID)
	if t == nil || sessionID == "" || occurrenceID == "" || requestID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if replayErr := t.replayEventsLocked(ctx); replayErr != nil && t.hasPendingSpoolForSessionLocked(sessionID) {
		return replayErr
	}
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
// requestID and durably associated committed responseID. Unrelated responses
// and unbound requests are refused without consuming pending occurrences.
// Transient lookup or persistence errors are spooled and surfaced.
func (t *CoordinationDeniedTracker) CommitCoordinationDenied(ctx context.Context, sessionID, occurrenceID, requestID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	occurrenceID = strings.TrimSpace(occurrenceID)
	requestID = strings.TrimSpace(requestID)
	responseID = strings.TrimSpace(responseID)
	if t == nil || sessionID == "" || occurrenceID == "" || requestID == "" {
		return nil
	}
	ev := coordinationDeniedEvent{
		SessionID: sessionID, Kind: transitionAck,
		OccurrenceID: occurrenceID, RequestID: requestID, ResponseID: responseID,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if replayErr := t.replayEventsLocked(ctx); replayErr != nil && t.hasPendingSpoolForSessionLocked(sessionID) {
		return errors.Join(replayErr, t.appendEventLocked(ev))
	}

	st, err := t.loadStateLocked(ctx, sessionID)
	if err != nil {
		return errors.Join(err, t.appendEventLocked(ev))
	}
	if isDelivered(st, occurrenceID, requestID, responseID) {
		return nil
	}
	if st.BoundRequests == nil || st.BoundRequests[requestID] != occurrenceID {
		return ErrCoordinationRequestMismatch
	}
	committedRespID, err := t.committedResponseForRequest(ctx, sessionID, requestID)
	if err != nil {
		return errors.Join(err, t.appendEventLocked(ev))
	}
	if committedRespID == "" {
		return ErrCoordinationResponseNotCommitted
	}
	if committedRespID != responseID {
		return ErrCoordinationResponseMismatch
	}
	if !applyCommittedAck(st, occurrenceID, requestID, responseID) {
		return ErrCoordinationRequestMismatch
	}
	if err := t.saveStateLocked(ctx, sessionID, st); err != nil {
		return errors.Join(err, t.appendEventLocked(ev))
	}
	t.deleteResponseProvenanceKeysLocked(ctx, []string{coordinationDeniedResponseKey(sessionID, requestID)})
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
