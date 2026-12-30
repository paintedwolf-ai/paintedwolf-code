package watch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerWatchStateSnapshot provides initial reconciliation facts for coordinator worker and scan watches.
type WorkerWatchStateSnapshot struct {
	OpenDecisions            []OpenWorkerDecisionFact
	SettledWorkers           []SettledWorkerFact
	AllWorkersIdle           bool
	HasWorkerCycle           bool
	OverlayPromotePending    bool
	WholeSetInterruptReason  workeroutcomes.WaitInterruptReason
	WholeSetInterruptHandles []string
	ParentGeneration         int64
	HasParentGeneration      bool
	CompletedScans           []ScanDoneFact
}

// OpenWorkerDecisionFact describes an already-open worker decision at registration time.
type OpenWorkerDecisionFact struct {
	WorkerHandle string
	JobID        string
	Request      api.WorkerDecisionRequest
}

// SettledWorkerFact describes a terminal worker round for handle reconciliation.
type SettledWorkerFact struct {
	WorkerHandle string
	JobID        string
	Status       api.WorkerStatus
	Summary      string
}

// Outcomes a settled worker round reports to its watches.
const (
	WorkerOutcomeSatisfied     = "satisfied"
	WorkerOutcomeFailed        = "failed"
	WorkerOutcomeNeedsDecision = "needs_decision"
)

// TerminalWorkerOutcome classifies a settled worker round's status into the
// outcome its watches report. A live event carries the round's summary status
// and a replay carries its job status; the failed values of the two sets are
// the same word, so both classify through this one function.
func TerminalWorkerOutcome(status string) string {
	switch status {
	case string(api.WorkerSummaryStatusFailed):
		return WorkerOutcomeFailed
	case string(api.WorkerSummaryStatusNeedsDecision):
		return WorkerOutcomeNeedsDecision
	default:
		return WorkerOutcomeSatisfied
	}
}

// ScanDoneFact describes a requested code scan for reconciliation or terminal notification.
type ScanDoneFact struct {
	ScanID        string
	Status        string
	Categories    string
	FindingsCount int
}

// WorkerWatchEvent describes a live worker lifecycle event delivered to a coordinator session.
type WorkerWatchEvent struct {
	Kind                     watchkind.WorkerEvent
	WorkerHandle             string
	JobID                    string
	Outcome                  string
	Status                   string
	Summary                  string
	OccurrenceID             string
	AllWorkersIdle           bool
	OverlayPromotePending    bool
	WholeSetUnknown          bool
	WholeSetInterruptReason  workeroutcomes.WaitInterruptReason
	WholeSetInterruptHandles []string
	ParentGeneration         int64
	HasParentGeneration      bool
}

// CoordinatorStateLookup resolves initial snapshot facts for coordinator watches on registration.
type CoordinatorStateLookup func(ctx context.Context, sessionID string) (WorkerWatchStateSnapshot, error)

// AuthorityChecker rechecks whether a watch owner still holds the grants and scope required by reg.
type AuthorityChecker func(ctx context.Context, reg Registration) (allowed bool, reason AuthorityReason, err error)

func DecisionOccurrenceID(jobID string, req api.WorkerDecisionRequest) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(jobID) + "\x00" + strings.TrimSpace(req.Question) + "\x00" + strings.Join(req.Options, "\x1f")))
	return "worker_decision:" + strings.TrimSpace(jobID) + ":" + hex.EncodeToString(sum[:8])
}

// Worker watch decision cursor statuses.
const (
	decisionStatusOpen   = "open"
	decisionStatusClosed = "closed"
)

func decisionStatusCursorKey(workerHandle string) string {
	return "decision_status:" + strings.TrimSpace(workerHandle)
}

func levelArmedCursorKey(kind string, altIdx int) string {
	return fmt.Sprintf("level:%s:armed:%d", kind, altIdx)
}

func levelEpisodeCursorKey(kind string, altIdx int) string {
	return fmt.Sprintf("level:%s:ep:%d", kind, altIdx)
}

func needsCoordinatorFacts(conditions []awaitstore.Condition) bool {
	for _, cond := range conditions {
		if watchkind.Is(cond.Kind, watchkind.NeedsCoordinatorSnapshot) {
			return true
		}
	}
	return false
}

func collectInitialCoordinatorMatches(ctx context.Context, s *Store, req RegisterRequest) ([]MatchInput, map[string]string, *awaitstore.ParentGenerationGuard, error) {
	if req.Owner.Kind != OwnerSession {
		return nil, nil, nil, nil
	}
	if !needsCoordinatorFacts(req.Conditions) {
		return nil, nil, nil, nil
	}
	watchesAllWorkersIdle := false
	for _, cond := range req.Conditions {
		if cond.Kind == "all_workers_idle" {
			watchesAllWorkersIdle = true
			break
		}
	}
	snap, ok, err := lookupCoordinatorState(s, ctx, req.Owner.SessionID)
	if err != nil || !ok {
		return nil, nil, nil, err
	}
	var guard *awaitstore.ParentGenerationGuard
	if watchesAllWorkersIdle && snap.HasParentGeneration && strings.TrimSpace(req.Owner.SessionID) != "" {
		guard = &awaitstore.ParentGenerationGuard{
			ParentSessionID: strings.TrimSpace(req.Owner.SessionID),
			Expected:        snap.ParentGeneration,
		}
	}

	matches, cursors := coordinatorSnapshotMatches(req, snap, false)
	return matches, cursors, guard, nil
}

func coordinatorSnapshotMatches(req RegisterRequest, snap WorkerWatchStateSnapshot, replay bool) ([]MatchInput, map[string]string) {
	var out []MatchInput
	cursors := map[string]string{}
	for altIdx, cond := range req.Conditions {
		switch cond.Kind {
		case "worker_decision_needed":
			for _, dec := range snap.OpenDecisions {
				if !workerHandleSelected(cond.Handles, dec.WorkerHandle, dec.JobID) {
					continue
				}
				occ := DecisionOccurrenceID(dec.JobID, dec.Request)
				handle := nonEmptyHandle(dec.WorkerHandle, dec.JobID)
				cursors[decisionStatusCursorKey(handle)] = decisionStatusOpen
				out = append(out, MatchInput{
					SourceKind:        "worker_decision_needed",
					OccurrenceID:      occ,
					Outcome:           awaitstore.OutcomeNeedsDecision,
					ClaimPresentation: true,
					Evidence: map[string]any{
						"kind":            "worker_decision_needed",
						"worker":          handle,
						"job_id":          dec.JobID,
						"question":        dec.Request.Question,
						"options":         dec.Request.Options,
						"blocker_class":   string(dec.Request.BlockerClass),
						"decision_status": decisionStatusOpen,
					},
				})
				if !req.Repeat {
					return out, cursors
				}
			}
		case "worker_failed":
			for _, w := range snap.SettledWorkers {
				if len(cond.Handles) == 0 {
					key := "worker:baseline:" + w.JobID
					if !replay {
						cursors[key] = "seen"
						continue
					}
					if req.Cursors[key] != "" {
						continue
					}
				}
				if TerminalWorkerOutcome(string(w.Status)) != WorkerOutcomeFailed || !workerHandleSelected(cond.Handles, w.WorkerHandle, w.JobID) {
					continue
				}
				handle := nonEmptyHandle(w.WorkerHandle, w.JobID)
				out = append(out, MatchInput{
					SourceKind:   "worker_failed",
					OccurrenceID: "worker_terminal:" + w.JobID,
					Outcome:      awaitstore.OutcomeFailed,
					Evidence: map[string]any{
						"kind":    "worker_failed",
						"worker":  handle,
						"job_id":  w.JobID,
						"summary": w.Summary,
					},
				})
				if !req.Repeat {
					return out, cursors
				}
			}
		case "next_worker_done":
			for _, w := range snap.SettledWorkers {
				if len(cond.Handles) == 0 {
					key := "worker:baseline:" + w.JobID
					if !replay {
						cursors[key] = "seen"
						continue
					}
					if req.Cursors[key] != "" {
						continue
					}
				}
				if !workerHandleSelected(cond.Handles, w.WorkerHandle, w.JobID) {
					continue
				}
				handle := nonEmptyHandle(w.WorkerHandle, w.JobID)
				outcome := awaitstore.Outcome(TerminalWorkerOutcome(string(w.Status)))
				out = append(out, MatchInput{
					SourceKind:   "next_worker_done",
					OccurrenceID: "worker_terminal:" + w.JobID,
					Outcome:      outcome,
					Evidence: map[string]any{
						"kind":    "next_worker_done",
						"worker":  handle,
						"job_id":  w.JobID,
						"status":  string(w.Status),
						"summary": w.Summary,
					},
				})
				if !req.Repeat {
					return out, cursors
				}
			}
		case "all_workers_idle":
			if replay {
				continue
			}
			if match, matchCursors, ok := initialAllWorkersIdleMatch(req.Owner.SessionID, snap, altIdx); ok {
				for k, v := range matchCursors {
					cursors[k] = v
				}
				out = append(out, match)
				if !req.Repeat {
					return out, cursors
				}
			}
		case "overlay_promote_pending":
			if replay {
				continue
			}
			if snap.OverlayPromotePending {
				cursors[levelArmedCursorKey("overlay_promote_pending", altIdx)] = "false"
				cursors[levelEpisodeCursorKey("overlay_promote_pending", altIdx)] = "1"
				out = append(out, MatchInput{
					SourceKind:   "overlay_promote_pending",
					OccurrenceID: fmt.Sprintf("overlay_promote_pending:%d:ep1", altIdx),
					Outcome:      awaitstore.OutcomeSatisfied,
					Evidence:     map[string]any{"kind": "overlay_promote_pending"},
				})
				if !req.Repeat {
					return out, cursors
				}
			}
		case "scan_done":
			for _, sc := range snap.CompletedScans {
				out = append(out, MatchInput{
					SourceKind:   "scan_done",
					OccurrenceID: "scan_done:" + sc.ScanID,
					Outcome:      awaitstore.OutcomeSatisfied,
					Evidence: map[string]any{
						"kind":           "scan_done",
						"scan_id":        sc.ScanID,
						"status":         sc.Status,
						"categories":     sc.Categories,
						"findings_count": sc.FindingsCount,
					},
				})
				if !req.Repeat {
					return out, cursors
				}
			}
		}
	}
	return out, cursors
}

// DeliverWorkerDecisionOpened delivers an open worker decision to matching
// watches, scheduling KindProducerReplay internally on any failure.
func (s *Store) DeliverWorkerDecisionOpened(ctx context.Context, parentSessionID, workerHandle, jobID string, req api.WorkerDecisionRequest) bool {
	claimed, err := s.RecordWorkerDecisionOpened(ctx, parentSessionID, workerHandle, jobID, req)
	if err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch worker decision open dropped on non-retryable error", "session_id", parentSessionID, "error", err)
	}
	return claimed
}

// RecordWorkerDecisionOpened delivers an open worker decision to matching coordinator watches
// without answering or clearing the underlying decision.
func (s *Store) RecordWorkerDecisionOpened(ctx context.Context, parentSessionID, workerHandle, jobID string, req api.WorkerDecisionRequest) (bool, error) {
	if !s.Configured() || strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(jobID) == "" {
		return false, nil
	}
	regs, err := liveSessionWatches(s, ctx, parentSessionID)
	if err != nil {
		s.ScheduleSessionReplay(ctx, parentSessionID, err)
		return false, err
	}
	if len(regs) == 0 {
		return false, nil
	}
	handle := nonEmptyHandle(workerHandle, jobID)
	occ := DecisionOccurrenceID(jobID, req)
	claimedAny := false
	var errs []error

	for _, reg := range regs {
		for _, cond := range reg.Conditions {
			if !watchkind.Is(cond.Kind, watchkind.MatchesWorkerDecision) {
				continue
			}
			if !workerHandleSelected(cond.Handles, workerHandle, jobID) {
				continue
			}
			_, outcome, rErr := recordObservationOutcome(ctx, s, reg.WatchID, MatchInput{
				SourceKind:   cond.Kind,
				OccurrenceID: occ,
				Outcome:      awaitstore.OutcomeNeedsDecision,
				Evidence: map[string]any{
					"kind":            cond.Kind,
					"worker":          handle,
					"job_id":          jobID,
					"question":        req.Question,
					"options":         req.Options,
					"blocker_class":   string(req.BlockerClass),
					"decision_status": decisionStatusOpen,
				},
			}, map[string]string{decisionStatusCursorKey(handle): decisionStatusOpen}, &PresentationDecision{})
			if rErr != nil {
				(watchRetry{store: s}).scheduleWatchReplay(ctx, reg.WatchID, rErr)
				errs = append(errs, rErr)
				break
			}
			if outcome == observationRecorded || outcome == observationAlreadyRecorded {
				claimedAny = true
			}
			break
		}
	}
	return claimedAny, errors.Join(errs...)
}

// DeliverWorkerDecisionClosed updates the observed decision status on matching
// watches, scheduling session replay internally on any retryable failure.
func (s *Store) DeliverWorkerDecisionClosed(ctx context.Context, parentSessionID, workerHandle, jobID, status string) {
	if err := s.RecordWorkerDecisionClosed(ctx, parentSessionID, workerHandle, jobID, status); err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch worker decision close dropped on non-retryable error", "session_id", parentSessionID, "error", err)
	}
}

// RecordWorkerDecisionClosed updates the observed decision status (closed or retried) on matching watches
// so Inspect and subsequent batch deliveries report the current status.
func (s *Store) RecordWorkerDecisionClosed(ctx context.Context, parentSessionID, workerHandle, jobID, status string) error {
	err := recordWorkerDecisionClosed(ctx, s, parentSessionID, workerHandle, jobID, status)
	if err != nil {
		s.ScheduleSessionReplay(ctx, parentSessionID, err)
	}
	return err
}

func recordWorkerDecisionClosed(ctx context.Context, s *Store, parentSessionID, workerHandle, jobID, status string) error {
	if !s.Configured() || strings.TrimSpace(parentSessionID) == "" {
		return nil
	}
	if strings.TrimSpace(status) == "" {
		return fmt.Errorf("%w: watch: worker decision close status required", ErrNonRetryable)
	}
	return closeDecisionStatus(ctx, s, strings.TrimSpace(parentSessionID), "", nonEmptyHandle(workerHandle, jobID), status)
}

// DeliverWorkerEvent delivers a worker watch event, scheduling per-watch
// replay (or bounded retry for transient notices/messages) on failure and
// returning whether any live watch waits for this event.
func (s *Store) DeliverWorkerEvent(ctx context.Context, parentSessionID string, ev WorkerWatchEvent) bool {
	claimed, err := s.RecordWorkerEvent(ctx, parentSessionID, ev)
	if err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch worker event dropped on non-retryable error", "session_id", parentSessionID, "error", err)
	}
	return claimed
}

// RecordWorkerEvent records worker completion, failure, notice, message, idle, and overlay transitions.
func (s *Store) RecordWorkerEvent(ctx context.Context, parentSessionID string, ev WorkerWatchEvent) (bool, error) {
	if !s.Configured() || strings.TrimSpace(parentSessionID) == "" {
		return false, nil
	}
	regs, err := liveSessionWatches(s, ctx, parentSessionID)
	if err != nil {
		s.ScheduleSessionReplay(ctx, parentSessionID, err)
		return false, err
	}
	if len(regs) == 0 {
		return false, nil
	}
	handle := nonEmptyHandle(ev.WorkerHandle, ev.JobID)
	occ := strings.TrimSpace(ev.OccurrenceID)
	if occ == "" && ev.JobID != "" {
		occ = fmt.Sprintf("worker_%s:%s", ev.Kind, ev.JobID)
	}
	claimed := false
	var errs []error

	for _, reg := range regs {
		var regErr error
		for altIdx, cond := range reg.Conditions {
			switch cond.Kind {
			case "next_worker_done":
				if ev.Kind.SettlesNextWorkerDone() &&
					workerHandleSelected(cond.Handles, ev.WorkerHandle, ev.JobID) {
					outcome := awaitstore.Outcome(strings.TrimSpace(ev.Outcome))
					if outcome == "" {
						errs = append(errs, fmt.Errorf("%w: watch: worker event outcome required for %s", ErrNonRetryable, occ))
						continue
					}
					input := MatchInput{
						SourceKind:   "next_worker_done",
						OccurrenceID: occ,
						Outcome:      outcome,
						Evidence: map[string]any{
							"kind":    "next_worker_done",
							"worker":  handle,
							"job_id":  ev.JobID,
							"outcome": string(outcome),
							"status":  ev.Status,
							"summary": ev.Summary,
						},
					}
					obs, rErr := claimAndRecordSessionWatch(s, ctx, reg.WatchID, input)
					if rErr != nil {
						claimed = true
						if ev.Kind == watchkind.WorkerEventNotice || ev.Kind == watchkind.WorkerEventMessage {
							(watchRetry{store: s}).scheduleWorkerNoticeRetry(ctx, reg.WatchID, input, rErr)
							errs = append(errs, rErr)
						} else {
							if ev.Kind == watchkind.WorkerEventTerminal {
								(watchRetry{store: s}).recordPendingWorkerWake(reg.WatchID, pendingWorkerWake{
									parentSessionID: parentSessionID,
									jobID:           ev.JobID,
									status:          ev.Status,
									occurrenceID:    input.OccurrenceID,
								})
							}
							regErr = errors.Join(regErr, rErr)
						}
					} else if obs == observationRecorded || obs == observationAlreadyRecorded {
						claimed = true
					}
				}
			case "worker_failed":
				if ev.Kind.ReportsFailure() && (awaitstore.Outcome(ev.Outcome) == awaitstore.OutcomeFailed || api.WorkerSummaryStatus(ev.Status) == api.WorkerSummaryStatusFailed) &&
					workerHandleSelected(cond.Handles, ev.WorkerHandle, ev.JobID) {
					failOcc := occ
					if failOcc == "" {
						failOcc = "worker_failed:" + ev.JobID
					}
					obs, rErr := claimAndRecordSessionWatch(s, ctx, reg.WatchID, MatchInput{
						SourceKind:   "worker_failed",
						OccurrenceID: failOcc,
						Outcome:      awaitstore.OutcomeFailed,
						Evidence: map[string]any{
							"kind":    "worker_failed",
							"worker":  handle,
							"job_id":  ev.JobID,
							"summary": ev.Summary,
						},
					})
					if rErr != nil {
						claimed = true
						if ev.Kind == watchkind.WorkerEventTerminal {
							(watchRetry{store: s}).recordPendingWorkerWake(reg.WatchID, pendingWorkerWake{
								parentSessionID: parentSessionID,
								jobID:           ev.JobID,
								status:          ev.Status,
								occurrenceID:    failOcc,
							})
						}
						regErr = errors.Join(regErr, rErr)
					} else if obs == observationRecorded || obs == observationAlreadyRecorded {
						claimed = true
					}
				}
			case "all_workers_idle":
				ok, err := evaluateAllWorkersIdleEvent(s, ctx, reg, altIdx, ev)
				if err != nil {
					regErr = errors.Join(regErr, err)
					continue
				}
				if ok {
					claimed = true
				}
			case "overlay_promote_pending":
				ok, err := evaluateLevelCondition(s, ctx, reg, altIdx, "overlay_promote_pending", ev.OverlayPromotePending)
				if err != nil {
					regErr = errors.Join(regErr, err)
					continue
				}
				if ok {
					claimed = true
				}
			}
		}
		if regErr != nil {
			(watchRetry{store: s}).scheduleWatchReplay(ctx, reg.WatchID, regErr)
			errs = append(errs, regErr)
		}
	}
	return claimed, errors.Join(errs...)
}

func (r watchRetry) scheduleWorkerNoticeRetry(ctx context.Context, watchID string, input MatchInput, err error) {
	s := r.store
	key := "worker_notice:" + watchID + ":" + input.OccurrenceID
	(watchRetry{store: s}).scheduleEventRetry(ctx, key, err, func(retryCtx context.Context) error {
		var state string
		qErr := s.db.QueryRowContext(retryCtx, `SELECT state FROM watch_registrations WHERE watch_id = ?`, watchID).Scan(&state)
		if errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && state != string(StateLive)) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		_, rErr := claimAndRecordSessionWatch(s, retryCtx, watchID, input)
		return rErr
	})
}

func evaluateLevelCondition(s *Store, ctx context.Context, reg Registration, altIdx int, kind string, satisfied bool) (bool, error) {
	armedKey := levelArmedCursorKey(kind, altIdx)
	epKey := levelEpisodeCursorKey(kind, altIdx)
	armed := reg.Cursors[armedKey] != "false"
	if !satisfied {
		if !armed {
			if err := updateWatchCursor(s, ctx, reg.WatchID, armedKey, "true"); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if !armed {
		return false, nil
	}
	ep, _ := strconv.Atoi(reg.Cursors[epKey])
	ep++
	occID := fmt.Sprintf("%s:%d:ep%d", kind, altIdx, ep)
	_, ok, err := s.RecordMatch(ctx, reg.WatchID, MatchInput{
		SourceKind:   kind,
		OccurrenceID: occID,
		Outcome:      awaitstore.OutcomeSatisfied,
		Evidence:     map[string]any{"kind": kind},
	}, map[string]string{
		armedKey: "false",
		epKey:    strconv.Itoa(ep),
	})
	return ok, err
}

func claimAndRecordSessionWatch(s *Store, ctx context.Context, watchID string, input MatchInput) (observationOutcome, error) {
	_, outcome, err := recordObservationOutcome(ctx, s, watchID, input, nil, &PresentationDecision{})
	return outcome, err
}

// DeliverScanDone delivers a finished code scan to matching live watches,
// scheduling KindProducerReplay internally on any failure.
func (s *Store) DeliverScanDone(ctx context.Context, sessionID string, scan ScanDoneFact) bool {
	claimed, err := s.RecordScanDone(ctx, sessionID, scan)
	if err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch scan done dropped on non-retryable error", "session_id", sessionID, "error", err)
	}
	return claimed
}

// RecordScanDone delivers a finished code scan to matching live watches in sessionID.
func (s *Store) RecordScanDone(ctx context.Context, sessionID string, scan ScanDoneFact) (bool, error) {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(scan.ScanID) == "" {
		return false, nil
	}
	regs, err := liveSessionWatches(s, ctx, sessionID)
	if err != nil {
		s.ScheduleSessionReplay(ctx, sessionID, err)
		return false, err
	}
	if len(regs) == 0 {
		return false, nil
	}
	occ := "scan_done:" + strings.TrimSpace(scan.ScanID)
	claimed := false
	var errs []error
	for _, reg := range regs {
		hasScan := false
		for _, c := range reg.Conditions {
			if c.Kind == "scan_done" {
				hasScan = true
				break
			}
		}
		if !hasScan {
			continue
		}
		obs, rErr := claimAndRecordSessionWatch(s, ctx, reg.WatchID, MatchInput{
			SourceKind:   "scan_done",
			OccurrenceID: occ,
			Outcome:      awaitstore.OutcomeSatisfied,
			Evidence: map[string]any{
				"kind":           "scan_done",
				"scan_id":        scan.ScanID,
				"status":         scan.Status,
				"categories":     scan.Categories,
				"findings_count": scan.FindingsCount,
			},
		})
		if rErr != nil {
			(watchRetry{store: s}).scheduleWatchReplay(ctx, reg.WatchID, rErr)
			errs = append(errs, rErr)
			continue
		}
		if obs == observationRecorded || obs == observationAlreadyRecorded {
			claimed = true
		}
	}
	return claimed, errors.Join(errs...)
}

// LiveScanWatchSessions lists distinct coordinator sessions with a live scan_done watch.
func (s *Store) LiveScanWatchSessions(ctx context.Context) ([]string, error) {
	if !s.Configured() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT session_id FROM watch_registrations WHERE owner_kind = 'session' AND state = 'live' AND conditions_json LIKE '%scan_done%'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func liveSessionWatches(s *Store, ctx context.Context, sessionID string) ([]Registration, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND owner_kind = 'session' AND state = 'live' ORDER BY seq ASC`,
		strings.TrimSpace(sessionID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Registration
	for rows.Next() {
		reg, sErr := scanRegistration(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, reg)
	}
	return out, rows.Err()
}

func workerHandleSelected(wanted []string, workerHandle, jobID string) bool {
	if len(wanted) == 0 {
		return true
	}
	workerHandle = strings.TrimSpace(workerHandle)
	jobID = strings.TrimSpace(jobID)
	for _, raw := range wanted {
		h := strings.TrimSpace(raw)
		if h != "" && (h == workerHandle || h == jobID) {
			return true
		}
	}
	return false
}

func nonEmptyHandle(workerHandle, jobID string) string {
	if w := strings.TrimSpace(workerHandle); w != "" {
		return w
	}
	return strings.TrimSpace(jobID)
}

func extractDecisionStatusMap(cursors map[string]string) map[string]string {
	var out map[string]string
	for k, v := range cursors {
		if worker, ok := strings.CutPrefix(k, "decision_status:"); ok && worker != "" && v != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[worker] = v
		}
	}
	return out
}
