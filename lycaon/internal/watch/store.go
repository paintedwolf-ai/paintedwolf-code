package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/db"
)

// ProcessCompletionFact describes an already-finished command job for reconciliation.
type ProcessCompletionFact struct {
	OccurrenceID string
	Handle       string
	Outcome      awaitstore.Outcome
	Code         string
	Report       string
}

// ProcessLookup queries terminal receipts for exact command handles.
type ProcessLookup func(ctx context.Context, sessionID, handle string) (ProcessCompletionFact, bool, error)

// LeaseWakeFunc notifies runtime delivery when a parked wait lease settles.
type LeaseWakeFunc func(ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition)

// PlainWorkerWakeFunc wakes a parent session through the plain worker-outcome path
// when a failed watch retry later discovers the watch is no longer waiting.
type PlainWorkerWakeFunc func(ctx context.Context, parentSessionID, jobID, status string) error

type pendingWorkerWake struct {
	parentSessionID string
	jobID           string
	status          string
	occurrenceID    string
}

// Store manages durable watch registrations, matches, deliveries and wait selections.
type Store struct {
	db                    db.Handle
	clock                 Clock
	heap                  *DeadlineHeap
	sampler               *Sampler
	manifests             *manifestStore
	standing              *StandingEngine
	mu                    sync.RWMutex
	processLookup         ProcessLookup
	processOutputLookup   ProcessOutputLookup
	coordinatorLookup     CoordinatorStateLookup
	authority             AuthorityChecker
	onLeaseWake           LeaseWakeFunc
	onPlainWorkerWake     PlainWorkerWakeFunc
	wakeGate              AmbientWakeGate
	wakes                 wakeWorkers
	treeStopping          func(sessionID string) bool
	onProcessKickTransfer func(sessionID, handle string)
	onProcessObserve      func(sessionID, handle string)
	matchReceiptMint      MatchReceiptMint
	diagnostics           diagnosticObserver
	retryEventsMu         sync.Mutex
	retryEventSeq         uint64
	retryEvents           map[string]retryEventEntry
	pendingWakesMu        sync.Mutex
	pendingWorkerWakes    map[string][]pendingWorkerWake
}

// NewStore requires the authority checker that rechecks each owner's grants
// before matches are delivered or shown.
func NewStore(database db.Handle, clock Clock, authority AuthorityChecker) *Store {
	if authority == nil {
		panic("watch: NewStore requires an authority checker")
	}
	if clock == nil {
		clock = RealClock{}
	}
	s := &Store{
		db:          database,
		clock:       clock,
		authority:   authority,
		heap:        NewDeadlineHeap(),
		wakes:       newWakeWorkers(),
		sampler:     newSampler(),
		manifests:   newManifestStore(),
		diagnostics: defaultDiagnostics{},
	}
	s.standing = newStandingEngine(s)
	return s
}

func (s *Store) Standing() *StandingEngine {
	if s == nil {
		return nil
	}
	return s.standing
}

func (s *Store) Clock() Clock        { return s.clock }
func (s *Store) Heap() *DeadlineHeap { return s.heap }
func (s *Store) Database() db.Handle { return s.db }
func (s *Store) Configured() bool    { return s != nil && s.db != nil }

func (s *Store) SetProcessLookup(fn ProcessLookup) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.processLookup = fn
	s.mu.Unlock()
}

func (s *Store) SetProcessOutputLookup(fn ProcessOutputLookup) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.processOutputLookup = fn
	s.mu.Unlock()
}

func lookupProcessOutput(s *Store, ctx context.Context, sessionID, handle string, since int64) (bgprocess.ProcessOutputState, bool, error) {
	s.mu.RLock()
	fn := s.processOutputLookup
	s.mu.RUnlock()
	if fn == nil {
		return bgprocess.ProcessOutputState{}, false, nil
	}
	st, err := fn(ctx, sessionID, handle, since)
	return st, true, err
}

func (s *Store) SetCoordinatorStateLookup(fn CoordinatorStateLookup) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.coordinatorLookup = fn
	s.mu.Unlock()
}

// SetPlainWorkerWakeHandler installs the plain worker-outcome wake fallback
// used if a failed watch retry later discovers the watch is no longer waiting.
func (s *Store) SetPlainWorkerWakeHandler(fn PlainWorkerWakeFunc) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onPlainWorkerWake = fn
	s.mu.Unlock()
}

func (r watchRetry) recordPendingWorkerWake(watchID string, item pendingWorkerWake) {
	s := r.store
	if s == nil || strings.TrimSpace(watchID) == "" || strings.TrimSpace(item.parentSessionID) == "" || strings.TrimSpace(item.jobID) == "" {
		return
	}
	s.pendingWakesMu.Lock()
	if s.pendingWorkerWakes == nil {
		s.pendingWorkerWakes = make(map[string][]pendingWorkerWake)
	}
	for _, existing := range s.pendingWorkerWakes[watchID] {
		if existing.jobID == item.jobID && existing.occurrenceID == item.occurrenceID {
			s.pendingWakesMu.Unlock()
			return
		}
	}
	s.pendingWorkerWakes[watchID] = append(s.pendingWorkerWakes[watchID], item)
	s.pendingWakesMu.Unlock()
}

func (r watchRetry) hasPendingWorkerWakes(watchID string) bool {
	s := r.store
	if s == nil || watchID == "" {
		return false
	}
	s.pendingWakesMu.Lock()
	defer s.pendingWakesMu.Unlock()
	return len(s.pendingWorkerWakes[watchID]) > 0
}

func (r watchRetry) flushPendingWorkerWakes(ctx context.Context, watchID string) error {
	s := r.store
	if !s.Configured() || strings.TrimSpace(watchID) == "" {
		return nil
	}
	s.pendingWakesMu.Lock()
	items := s.pendingWorkerWakes[watchID]
	delete(s.pendingWorkerWakes, watchID)
	s.pendingWakesMu.Unlock()
	if len(items) == 0 {
		return nil
	}
	s.mu.RLock()
	wakeFn := s.onPlainWorkerWake
	s.mu.RUnlock()
	if wakeFn == nil {
		return nil
	}
	var requeue []pendingWorkerWake
	var errs []error
	for _, item := range items {
		var exists int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, item.parentSessionID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
		stopped, err := s.IsSessionStopped(ctx, item.parentSessionID)
		if err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
		if stopped {
			continue
		}
		var recordedCount int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM watch_matches m JOIN watch_registrations r ON r.watch_id = m.watch_id WHERE r.session_id = ? AND m.source_occurrence_id = ?`,
			item.parentSessionID, item.occurrenceID).Scan(&recordedCount); err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
		if recordedCount > 0 {
			continue
		}
		if err := wakeFn(ctx, item.parentSessionID, item.jobID, item.status); err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
	}
	if len(requeue) > 0 {
		s.pendingWakesMu.Lock()
		if s.pendingWorkerWakes == nil {
			s.pendingWorkerWakes = make(map[string][]pendingWorkerWake)
		}
		s.pendingWorkerWakes[watchID] = append(requeue, s.pendingWorkerWakes[watchID]...)
		s.pendingWakesMu.Unlock()
	}
	return errors.Join(errs...)
}

func lookupCoordinatorState(s *Store, ctx context.Context, sessionID string) (WorkerWatchStateSnapshot, bool, error) {
	s.mu.RLock()
	fn := s.coordinatorLookup
	s.mu.RUnlock()
	if fn == nil {
		return WorkerWatchStateSnapshot{}, false, nil
	}
	snap, err := fn(ctx, sessionID)
	return snap, true, err
}

func checkWatchAuthority(s *Store, ctx context.Context, reg Registration) (bool, AuthorityReason, error) {
	s.mu.RLock()
	authority := s.authority
	s.mu.RUnlock()
	return authority(ctx, reg)
}

// ProjectRootAuthority checks only that the project's current roots still
// cover the registration's root-bound conditions.
func ProjectRootAuthority(q db.DBTX) AuthorityChecker {
	return func(ctx context.Context, reg Registration) (bool, AuthorityReason, error) {
		if !reg.NeedsRootGrant() {
			return true, "", nil
		}
		current, err := ProjectAuthority(ctx, q, reg.Owner.ProjectID)
		if err != nil || !current.Covers(reg.Authority, reg.Conditions, nil) {
			return false, AuthorityReasonSourceUnavailable, err
		}
		return true, "", nil
	}
}

func retireWatchRuntime(s *Store, watchID string) {
	if s == nil || watchID == "" {
		return
	}
	s.heap.Remove(KindWatchExpiry, watchID)
	if !(watchRetry{store: s}).hasPendingWorkerWakes(watchID) {
		s.heap.Remove(KindProducerReplay, watchID)
	}
	s.heap.Remove(KindWatchTimer, watchID)
	s.heap.Remove(KindStandingTimer, watchID)
	s.heap.Remove(KindStandingGap, watchID)
	if s.sampler != nil {
		s.sampler.unsubscribeWatch(watchID, s.heap)
	}
	if s.manifests != nil {
		s.manifests.removeWatch(watchID)
	}
}

// NextDueWait returns the bounded duration until the next deadline heap entry falls due.
func (s *Store) NextDueWait(maxWait time.Duration) time.Duration {
	if s == nil || s.heap == nil {
		return maxWait
	}
	entry, ok := s.heap.Peek()
	if !ok {
		return maxWait
	}
	wait := entry.DueAt.Sub(s.clock.Now())
	if wait <= 0 {
		return 10 * time.Millisecond
	}
	if wait > maxWait {
		return maxWait
	}
	return wait
}

func (s *Store) SetProcessKickTransfer(fn func(sessionID, handle string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onProcessKickTransfer = fn
	s.mu.Unlock()
}

func (s *Store) SetProcessObserver(fn func(sessionID, handle string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onProcessObserve = fn
	s.mu.Unlock()
}

func notifyProcessKickTransfer(s *Store, sessionID, handle string) {
	s.mu.RLock()
	fn := s.onProcessKickTransfer
	s.mu.RUnlock()
	if fn != nil {
		fn(sessionID, handle)
	}
}

func notifyProcessObserve(s *Store, sessionID, handle string) {
	s.mu.RLock()
	fn := s.onProcessObserve
	s.mu.RUnlock()
	if fn != nil {
		fn(sessionID, handle)
	}
}

func (s *Store) SetLeaseWakeHandler(fn LeaseWakeFunc) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onLeaseWake = fn
	s.mu.Unlock()
}

func (s *Store) SetAmbientWakeGate(gate AmbientWakeGate) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.wakeGate = gate
	s.mu.Unlock()
}

func (s *Store) SetTreeStoppingFunc(fn func(sessionID string) bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.treeStopping = fn
	s.mu.Unlock()
}

func isTreeStopping(s *Store, sessionID string) bool {
	if s == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	s.mu.RLock()
	fn := s.treeStopping
	s.mu.RUnlock()
	return fn != nil && fn(strings.TrimSpace(sessionID))
}

func (s *Store) TriggerAmbientWake(ctx context.Context, sessionID string) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	s.mu.RLock()
	gate := s.wakeGate
	s.mu.RUnlock()
	if gate.DispatchTurn == nil {
		return false, nil
	}
	return TryScheduleAmbientWake(ctx, s, sessionID, gate)
}

func lookupProcess(s *Store, ctx context.Context, sessionID, handle string) (ProcessCompletionFact, bool, error) {
	s.mu.RLock()
	fn := s.processLookup
	s.mu.RUnlock()
	if fn == nil {
		return ProcessCompletionFact{}, false, nil
	}
	return fn(ctx, sessionID, handle)
}

func notifyLeaseWake(s *Store, ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition) {
	if lease.WorkerJobID == "" {
		defer s.OfferAmbientWake(lease.SessionID)
	}
	s.mu.RLock()
	fn := s.onLeaseWake
	s.mu.RUnlock()
	if fn != nil {
		fn(ctx, lease, winner)
	}
}

const registrationColumns = `watch_id, project_id, owner_kind, COALESCE(session_id, ''), COALESCE(worker_job_id, ''),
	COALESCE(owner_person_id, ''), handle, seq, COALESCE(derived_command_handle, ''), COALESCE(creating_invocation_id, ''),
	COALESCE(standing_draft, ''), conditions_json, authority_json, cursors_json, delivery, repeat,
	COALESCE(expires_at, ''), state, COALESCE(state_reason, ''), COALESCE(terminal_outcome, ''),
	slot_released, match_seq, overflow_count, COALESCE(overflow_summary_json, ''), COALESCE(final_receipt_id, ''),
	revision, created_at, updated_at, COALESCE(ended_at, '')`

type scanner interface {
	Scan(dest ...any) error
}

func scanRegistration(row scanner) (Registration, error) {
	var reg Registration
	var ownerKind, standingJSON, conditionsJSON, authorityJSON, cursorsJSON string
	var delivery, expiresAt, state, stateReason, outcome, overflowJSON string
	var createdAt, updatedAt, endedAt string
	var repeat, slotReleased int
	if err := row.Scan(
		&reg.WatchID, &reg.Owner.ProjectID, &ownerKind, &reg.Owner.SessionID, &reg.Owner.WorkerJobID,
		&reg.Owner.OwnerPersonID, &reg.Handle, &reg.Seq, &reg.DerivedCommandHandle, &reg.InvocationID,
		&standingJSON, &conditionsJSON, &authorityJSON, &cursorsJSON, &delivery, &repeat,
		&expiresAt, &state, &stateReason, &outcome,
		&slotReleased, &reg.Lifecycle.MatchSeq, &reg.Lifecycle.OverflowCount, &overflowJSON, &reg.Lifecycle.FinalReceiptID,
		&reg.Lifecycle.Revision, &createdAt, &updatedAt, &endedAt,
	); err != nil {
		return Registration{}, err
	}
	reg.Owner.Kind = OwnerKind(ownerKind)
	reg.Lifecycle.Delivery = DeliveryMode(delivery)
	reg.Lifecycle.Repeat = repeat == 1
	reg.Lifecycle.State = State(state)
	reg.Lifecycle.StateReason = stateReason
	reg.Lifecycle.Outcome = TerminalOutcome(outcome)
	reg.Lifecycle.SlotReleased = slotReleased == 1
	if expiresAt != "" {
		parsedExp, err := time.Parse(time.RFC3339Nano, expiresAt)
		if err != nil {
			return Registration{}, fmt.Errorf("parse watch expires_at: %w", err)
		}
		reg.Lifecycle.ExpiresAt = parsedExp.UTC()
	}
	if createdAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
			reg.CreatedAt = parsed.UTC()
		}
	}
	if updatedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, updatedAt); err == nil {
			reg.UpdatedAt = parsed.UTC()
		}
	}
	if endedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, endedAt); err == nil {
			u := parsed.UTC()
			reg.EndedAt = &u
		}
	}
	if standingJSON != "" {
		var draft StandingDraft
		if err := json.Unmarshal([]byte(standingJSON), &draft); err != nil {
			return Registration{}, err
		}
		reg.Standing = &draft
	}
	if err := json.Unmarshal([]byte(conditionsJSON), &reg.Conditions); err != nil {
		return Registration{}, err
	}
	if err := json.Unmarshal([]byte(authorityJSON), &reg.Authority); err != nil {
		return Registration{}, err
	}
	reg.Cursors = map[string]string{}
	if cursorsJSON != "" {
		if err := json.Unmarshal([]byte(cursorsJSON), &reg.Cursors); err != nil {
			return Registration{}, err
		}
	}
	if reg.Standing == nil && reg.Cursors[standingDraftCursorKey] != "" {
		var draft StandingDraft
		if json.Unmarshal([]byte(reg.Cursors[standingDraftCursorKey]), &draft) == nil {
			reg.Standing = &draft
		}
	}
	if overflowJSON != "" {
		var ov OverflowSummary
		if err := json.Unmarshal([]byte(overflowJSON), &ov); err != nil {
			return Registration{}, err
		}
		reg.Lifecycle.Overflow = &ov
	}
	return reg, nil
}

func loadRegistrationByHandleTx(ctx context.Context, tx *sql.Tx, owner Owner, handle string) (Registration, error) {
	owner = owner.Normalized()
	handle = strings.TrimSpace(handle)
	reg, err := scanRegistration(tx.QueryRowContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND handle = ?`,
		owner.SessionID, handle))
	if errors.Is(err, sql.ErrNoRows) {
		return Registration{}, &UnknownHandleError{Handle: handle}
	}
	if err != nil {
		return Registration{}, err
	}
	if reg.Owner.Kind != owner.Kind || reg.Owner.WorkerJobID != owner.WorkerJobID {
		return Registration{}, &UnknownHandleError{Handle: handle}
	}
	return reg, nil
}
