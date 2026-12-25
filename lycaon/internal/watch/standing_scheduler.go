package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
)

func (e *StandingEngine) RunNow(ctx context.Context, actorPersonID, projectID, watchID string, baseRevision int) (WatchRun, error) {
	if e == nil || !e.store.Configured() {
		return WatchRun{}, fmt.Errorf("watch store is not configured")
	}
	actorPersonID, projectID, watchID = strings.TrimSpace(actorPersonID), strings.TrimSpace(projectID), strings.TrimSpace(watchID)
	now := e.store.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)
	runID := uuid.NewString()
	runKey := standingRunKey(RunTriggerManual, runID)
	detailBytes, err := json.Marshal(map[string]any{"kind": "manual", "requested_at": now.UTC().Format(time.RFC3339)})
	if err != nil {
		return WatchRun{}, err
	}

	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return WatchRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
	sw, err := e.reviewedWatch(ctx, tx, actorPersonID, projectID, watchID, baseRevision, runWatch)
	if err != nil {
		return WatchRun{}, err
	}
	if activeID, hasActive, err := activeRunForWatchTx(ctx, tx, watchID); err != nil {
		return WatchRun{}, err
	} else if hasActive {
		return WatchRun{}, &RunActiveError{WatchID: watchID, RunID: activeID}
	}
	if err := verifyNewChatRoot(ctx, tx, projectID, sw.Target); err != nil {
		var invalid *ValidationError
		if errors.As(err, &invalid) && sw.State == StateEnabled {
			if pauseErr := suspendStandingTx(ctx, e, tx, sw, "target_unavailable"); pauseErr != nil {
				return WatchRun{}, pauseErr
			}
		}
		return WatchRun{}, err
	}
	dispatchedToday, err := countDispatchedRunsTodayTx(ctx, tx, watchID, sw.TimeZone, now)
	if err != nil {
		return WatchRun{}, err
	}
	if dispatchedToday >= sw.DailyRunCap {
		return WatchRun{}, &DailyCapReachedError{WatchID: watchID, DailyRunCap: sw.DailyRunCap}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_runs (
		run_id, watch_id, project_id, config_generation,run_key, status, scheduled_for, missed_count,
		condition_detail_json, prompt_snapshot, spend_limit_usd, allow_unpriced, created_at
	) VALUES (?, ?, ?, ?, ?, 'pending', ?, 0, ?, ?, ?, ?, ?)`,
		runID, watchID, projectID, sw.Revision, runKey, nowStr, string(detailBytes),
		sw.Prompt, sw.RunSpendLimitUSD, boolToInt(sw.AllowUnpriced), nowStr); err != nil {
		return WatchRun{}, err
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", projectID, "", watchID, runID, sw.Revision); err != nil {
		return WatchRun{}, err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return WatchRun{}, err
	}
	if err := e.DispatchProjectRuns(ctx, projectID); err != nil {
		return WatchRun{}, err
	}
	return getWatchRunByID(ctx, e.store, runID)
}

func armStandingWatchRuntime(e *StandingEngine, sw StandingWatch, now time.Time) {
	if sw.State != StateEnabled {
		retireWatchRuntime(e.store, sw.WatchID)
		return
	}
	if next, err := PreviewStandingSchedule(sw.Conditions, sw.TimeZone, sw.IntervalAnchor, now, 1); err == nil && len(next) > 0 {
		e.store.heap.Upsert(KindStandingTimer, sw.WatchID, next[0])
	} else {
		e.store.heap.Remove(KindStandingTimer, sw.WatchID)
	}
	subscribeWatchSampler(e.store, Registration{
		WatchID:    sw.WatchID,
		Owner:      Owner{Kind: OwnerPerson, ProjectID: sw.ProjectID, OwnerPersonID: sw.OwnerPersonID},
		Conditions: sw.Conditions,
		Authority:  sw.Authority,
		Lifecycle:  Lifecycle{State: StateEnabled, Repeat: true},
	}, now)
}

func handleStandingScheduleEntry(ctx context.Context, e *StandingEngine, key DeadlineKey, now time.Time) error {
	switch key.Kind {
	case KindStandingRetention:
		if err := pruneCompletedStandingWatches(ctx, e.store, now); err != nil {
			return err
		}
		e.store.heap.Upsert(KindStandingRetention, "", now.Add(6*time.Hour))
		return nil
	case KindStandingTimer:
		return fireStandingTimer(ctx, e, key.ID, now)
	case KindStandingGap:
		return flushPendingStandingChange(ctx, e, key.ID, now)
	case KindStandingRetry:
		return e.DispatchProjectRuns(ctx, key.ID)
	case KindStandingSession:
		return e.reconcileExecutions(ctx, key.ID)
	case KindStandingOutcome:
		return e.retryDispatchOutcome(ctx, key.ID)
	default:
		return fmt.Errorf("deadline kind %d is not standing schedule work", key.Kind)
	}
}

func recoverStandingWatches(ctx context.Context, e *StandingEngine, now time.Time) error {
	if err := pruneCompletedStandingWatches(ctx, e.store, now); err != nil {
		return err
	}
	e.store.heap.Upsert(KindStandingRetention, "", now.Add(6*time.Hour))

	var left bootrecovery.Items
	enabledRegs, err := queryEnabledStandingRegistrations(ctx, e.store)
	if err := left.Listed(err); err != nil {
		return errors.Join(err, left.Err())
	}
	projects, err := queryActiveStandingRunProjects(ctx, e.store)
	if err != nil {
		return err
	}

	for _, reg := range enabledRegs {
		projects[reg.Owner.ProjectID] = true
		for altIdx, cond := range reg.Conditions {
			if cond.Kind == "file_change" {
				if snap, _ := decodePersistedManifest(reg.Cursors[fileManifestCursorKey(altIdx)]); snap != nil {
					e.store.manifests.set(reg.WatchID, altIdx, snap)
				}
			}
		}
		if hasStandingTimer(reg.Conditions) {
			e.store.heap.Upsert(KindStandingTimer, reg.WatchID, now)
		}
		if reg.Cursors[standingPendingChangeKey] != "" {
			e.store.heap.Upsert(KindStandingGap, reg.WatchID, now)
		}
		if hasStandingSourceCondition(reg.Conditions) {
			subscribeWatchSampler(e.store, reg, now)
			if _, err := reconcileSourceWatch(e.store, ctx, reg); err != nil {
				slog.WarnContext(ctx, "Standing source recovery deferred to sampler", "watch_id", reg.WatchID, "cause", fmt.Sprintf("%T", err))
			}
		}
	}

	if err := left.Listed(e.recoverExecutions(ctx)); err != nil {
		return errors.Join(err, left.Err())
	}
	for pid := range projects {
		e.store.heap.Upsert(KindStandingRetry, pid, now)
	}
	return left.Err()
}

func queryEnabledStandingRegistrations(ctx context.Context, s *Store) ([]Registration, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE owner_kind = 'person' AND state = 'enabled' ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var left bootrecovery.Items
	var enabledRegs []Registration
	for rows.Next() {
		reg, readErr := scanRegistration(rows)
		if reg.WatchID == "" {
			return nil, readErr
		}
		if err := left.Settled(ctx, bootrecovery.ItemWatch, reg.WatchID, readErr); err != nil {
			return nil, err
		}
		if readErr == nil {
			enabledRegs = append(enabledRegs, reg)
		}
	}
	return enabledRegs, errors.Join(rows.Err(), left.Err())
}

func queryActiveStandingRunProjects(ctx context.Context, s *Store) (map[string]bool, error) {
	projects := map[string]bool{}
	rRows, rErr := s.db.QueryContext(ctx, busyStandingRunProjectsSQL)
	if rErr != nil {
		return nil, rErr
	}
	defer func() { _ = rRows.Close() }()
	for rRows.Next() {
		var pid string
		if err := rRows.Scan(&pid); err != nil {
			return nil, err
		}
		if pid != "" {
			projects[pid] = true
		}
	}
	return projects, rRows.Err()
}

func standingTriggerPeriod(conds []awaitstore.Condition, tz string, anchor, occurrence time.Time) time.Duration {
	best, found := MaxCatchupWindow, false
	for _, c := range conds {
		if c.Kind != "timer" {
			continue
		}
		d := MaxCatchupWindow
		switch {
		case c.EveryMinutes > 0:
			d = time.Duration(c.EveryMinutes) * time.Minute
		case c.Calendar != nil:
			cc := c
			if strings.TrimSpace(cc.TimeZone) == "" {
				cc.TimeZone = tz
			}
			if next, err := NextTimerOccurrences(cc, anchor, occurrence, 1); err == nil && len(next) > 0 {
				d = next[0].Sub(occurrence)
			}
		}
		if d > 0 && (!found || d < best) {
			best, found = d, true
		}
	}
	return best
}

type coalescedStandingChange struct {
	Alternative  int            `json:"alternative"`
	OccurrenceID string         `json:"occurrence_id"`
	SourceKind   string         `json:"source_kind"`
	Evidence     map[string]any `json:"evidence"`
	ObservedAt   string         `json:"observed_at"`
}

type persistedGateBaseline struct {
	Kind      string            `json:"kind"`
	GitState  string            `json:"git_state,omitempty"`
	Manifest  map[string]string `json:"manifest,omitempty"`
	LedgerOrd int64             `json:"ledger_ord,omitempty"`
}

func initStandingBaselines(ctx context.Context, e *StandingEngine, actor string, in preparedStandingInput, cursors map[string]string) (map[int]map[string]string, string, error) {
	if err := e.verifyCapture(ctx, e.store.db, actor, in); err != nil {
		return nil, "", err
	}
	fakeReq := RegisterRequest{
		Owner: Owner{Kind: OwnerPerson, ProjectID: in.ProjectID}, Conditions: in.Conditions,
		Authority: in.Authority, Cursors: cursors, Repeat: true,
	}
	manifests, _, sourceLost, err := initFileAndGitBaselines(ctx, e.store, &fakeReq)
	if err != nil {
		return nil, "", err
	}
	if sourceLost {
		return nil, "", &ValidationError{Code: policycode.WatchConditionInvalid, Field: "conditions", Message: "watch root or repository is unavailable"}
	}
	var gateBaseline string
	if in.Gate != nil {
		if err := e.verifyCapture(ctx, e.store.db, actor, in); err != nil {
			return nil, "", err
		}
		gb, gErr := captureStandingGateBaseline(ctx, e.store, in.ProjectID, in.Authority, *in.Gate)
		if gErr != nil {
			var read *gateReadError
			if errors.As(gErr, &read) {
				return nil, "", &ValidationError{Code: policycode.WatchConditionInvalid, Field: read.field, Message: read.Error()}
			}
			return nil, "", gErr
		}
		raw, mErr := json.Marshal(gb)
		if mErr != nil {
			return nil, "", mErr
		}
		gateBaseline = string(raw)
	}
	return manifests, gateBaseline, nil
}

// An established gate can recover after a failed source read.
type gateReadError struct {
	field string
	error
}

func captureStandingGateBaseline(ctx context.Context, s *Store, projectID string, auth Authority, gate awaitstore.Condition) (persistedGateBaseline, error) {
	grant, ok := boundWatchRoot(auth, gate.Root)
	if !ok || grant.Path == "" {
		return persistedGateBaseline{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "gate.root", Message: "gate root is unavailable"}
	}
	switch gate.Kind {
	case "git_ref":
		oid, exists, err := git.ResolveFullRef(grant.Path, gate.Ref)
		if err != nil {
			return persistedGateBaseline{}, &gateReadError{field: "gate.ref", error: err}
		}
		return persistedGateBaseline{Kind: "git_ref", GitState: formatGitRefState(oid, exists)}, nil
	case "file_change":
		ord, err := currentProjectLedgerOrdinal(s, ctx, projectID)
		if err != nil {
			return persistedGateBaseline{}, err
		}
		snap, exceeded, reason, err := scanBoundedManifest(ctx, grant.Path, gate.Path, gate.Glob)
		if err != nil {
			return persistedGateBaseline{}, &gateReadError{field: "gate.path", error: err}
		}
		if exceeded {
			return persistedGateBaseline{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "gate.path", Message: "gate scope exceeded manifest budget: " + reason}
		}
		return persistedGateBaseline{Kind: "file_change", Manifest: snap, LedgerOrd: ord}, nil
	default:
		return persistedGateBaseline{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "gate.kind", Message: "unsupported gate kind"}
	}
}

func parsePersistedGateBaseline(raw string) (persistedGateBaseline, bool) {
	var prev persistedGateBaseline
	if json.Unmarshal([]byte(raw), &prev) != nil {
		return persistedGateBaseline{}, false
	}
	return prev, true
}

func evaluateStandingGate(ctx context.Context, e *StandingEngine, sw StandingWatch) (bool, string, error) {
	if sw.Gate == nil {
		return true, "", nil
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return false, "", err
	}
	var rawBase string
	if err := e.store.db.QueryRowContext(ctx, `SELECT COALESCE(gate_baseline_json, '') FROM standing_watch_settings WHERE watch_id = ?`, sw.WatchID).Scan(&rawBase); err != nil {
		return false, "", err
	}
	cur, err := captureStandingGateBaseline(ctx, e.store, sw.ProjectID, sw.Authority, *sw.Gate)
	if err != nil {
		return false, "", err
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return false, "", err
	}
	curRaw, err := json.Marshal(cur)
	if err != nil {
		return false, "", err
	}
	if rawBase == "" {
		return false, string(curRaw), nil
	}
	prev, ok := parsePersistedGateBaseline(rawBase)
	if !ok || prev.Kind != cur.Kind {
		return false, "", &ValidationError{Code: policycode.WatchConditionInvalid, Field: "gate", Message: "invalid standing watch gate baseline"}
	}
	if sw.Gate.Kind == "git_ref" {
		return cur.GitState != prev.GitState, string(curRaw), nil
	}
	grant, ok := boundWatchRoot(sw.Authority, sw.Gate.Root)
	if !ok {
		return false, string(curRaw), nil
	}
	owner := Owner{Kind: OwnerPerson, ProjectID: sw.ProjectID, OwnerPersonID: sw.OwnerPersonID}
	effects, err := queryNewLedgerEffects(e.store, ctx, sw.WatchID, owner, grant, *sw.Gate, prev.LedgerOrd, cur.LedgerOrd)
	if err != nil {
		return false, "", err
	}
	if prev.Manifest == nil {
		prev.Manifest = map[string]string{}
	}
	for _, effect := range effects {
		if !effect.IsOwn {
			return true, string(curRaw), nil
		}
		applyLedgerEffect(prev.Manifest, effect)
	}
	return len(diffManifests(prev.Manifest, cur.Manifest)) > 0, string(curRaw), nil
}
