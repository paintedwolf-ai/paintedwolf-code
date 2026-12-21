package watch

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProjectAuthority returns only roots a project watch may observe.
func ProjectAuthority(ctx context.Context, q db.DBTX, projectID string) (Authority, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,label,path FROM project_roots WHERE project_id = ? AND kind != 'outside' ORDER BY is_primary DESC, added_at, id`, projectID)
	if err != nil {
		return Authority{}, err
	}
	defer func() { _ = rows.Close() }()
	var auth Authority
	for rows.Next() {
		var grant WatchRootGrant
		if err := rows.Scan(&grant.RootID, &grant.Label, &grant.Path); err != nil {
			return Authority{}, err
		}
		if confine.PathObservationRestricted(grant.Path) {
			continue
		}
		if auth.ProjectDir == "" {
			auth.ProjectDir = grant.Path
		}
		auth.Roots = append(auth.Roots, grant)
		auth.RootPaths = append(auth.RootPaths, grant.Path)
	}
	return auth, rows.Err()
}

// resolveWatchRootGrant is only for new selections. An ID cannot shadow another root's label.
func resolveWatchRootGrant(auth Authority, selection string) (WatchRootGrant, bool) {
	key := strings.TrimPrefix(strings.TrimSpace(selection), "@")
	var selected WatchRootGrant
	if key == "" {
		return selected, false
	}
	for _, root := range auth.Roots {
		if root.RootID != key && root.Label != key {
			continue
		}
		if selected.RootID != "" || root.RootID == "" || root.Path == "" {
			return WatchRootGrant{}, false
		}
		selected = root
	}
	return selected, selected.RootID != ""
}

func boundWatchRoot(auth Authority, id string) (WatchRootGrant, bool) {
	for _, root := range auth.Roots {
		if id != "" && root.RootID == id && root.Path != "" {
			return root, true
		}
	}
	return WatchRootGrant{}, false
}

// Covers compares only the selected roots. Renaming a label cannot change a stored binding.
func (auth Authority) Covers(saved Authority, conditions []awaitstore.Condition, gate *awaitstore.Condition) bool {
	covers := func(c awaitstore.Condition) bool {
		if !conditionNeedsRootGrant(c.Kind) {
			return true
		}
		old, ok := boundWatchRoot(saved, c.Root)
		current, exists := boundWatchRoot(auth, c.Root)
		return ok && exists && old.Path == current.Path && old.SourcePath == current.SourcePath && old.BranchID == current.BranchID && old.PrivateBranch == current.PrivateBranch
	}
	for _, c := range conditions {
		if !covers(c) {
			return false
		}
	}
	return gate == nil || covers(*gate)
}

// PersonAccess checks current host eligibility under the same snapshot as the mutation.
func PersonAccess(ctx context.Context, q db.DBTX, projectID, personID string) (bool, error) {
	var person people.Person
	err := q.QueryRowContext(ctx, `SELECT p.id, p.role FROM people p JOIN projects pr ON pr.id = ? WHERE p.id = ?`, projectID, personID).Scan(&person.ID, &person.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && people.MayInvoke(person, "runStandingWatchNow"), err
}

func requireActor(ctx context.Context, q db.DBTX, projectID, actor, watchID string) error {
	if caller, ok := people.Caller(ctx); ok && (caller.ID != actor || !people.MayInvoke(caller, "updateStandingWatch")) {
		return &NotOwnerError{WatchID: watchID}
	}
	allowed, err := PersonAccess(ctx, q, projectID, actor)
	if err != nil {
		return err
	}
	if !allowed {
		return &NotOwnerError{WatchID: watchID}
	}
	return nil
}

type standingAction string

const (
	scheduleWatch standingAction = "schedule"
	pauseWatch    standingAction = "pause"
	resumeWatch   standingAction = "resume"
	deleteWatch   standingAction = "delete"
	runWatch      standingAction = "run"
	editWatch     standingAction = "edit"
	replaceWatch  standingAction = "replace"
	takeWatch     standingAction = "take ownership of"
)

func (e *StandingEngine) reviewedWatch(ctx context.Context, q db.DBTX, actor, projectID, watchID string, revision int, action standingAction) (StandingWatch, error) {
	sw, err := getStandingWatch(ctx, q, projectID, watchID, e.store.clock.Now())
	if err != nil {
		return StandingWatch{}, err
	}
	if err := requireActor(ctx, q, projectID, actor, watchID); err != nil {
		return StandingWatch{}, err
	}
	if action != takeWatch && actor != sw.OwnerPersonID {
		return StandingWatch{}, &NotOwnerError{WatchID: watchID}
	}
	if revision <= 0 || revision != sw.Revision {
		return StandingWatch{}, &RevisionConflictError{WatchID: watchID, CurrentRevision: sw.Revision}
	}
	var valid bool
	switch action {
	case pauseWatch, scheduleWatch:
		valid = sw.State == StateEnabled
	case resumeWatch:
		valid = sw.State == StatePaused
	case deleteWatch:
		valid = true
	case takeWatch:
		valid = sw.State == StateDisabled
	case editWatch:
		valid = sw.State != StateCompleted
	case runWatch, replaceWatch:
		valid = sw.State == StateEnabled || sw.State == StatePaused
	}
	if !valid {
		return StandingWatch{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "state", Message: "cannot " + string(action) + " this watch in its current state"}
	}
	if action == resumeWatch || action == runWatch || action == scheduleWatch {
		if err := verifyStandingRoots(ctx, q, sw.ProjectID, sw.Authority, sw.Conditions, sw.Gate); err != nil {
			return StandingWatch{}, err
		}
	}
	if action == resumeWatch {
		if err := verifyNewChatRoot(ctx, q, projectID, sw.Target); err != nil {
			return StandingWatch{}, err
		}
	}
	return sw, nil
}

// CreateReserved selects exactly the primary project root for a new chat.
// Existing sessions remain valid after the last folder is detached.
func verifyNewChatRoot(ctx context.Context, q db.DBTX, projectID string, target StandingTarget) error {
	if target.Kind != api.StandingWatchTargetKindNewChat {
		return nil
	}
	_, err := db.New(q).GetPrimaryProjectRoot(ctx, projectID)
	if db.IsNoRows(err) {
		return invalidField("target.kind", "Attach a project folder or choose an existing chat before scheduling a new chat.")
	}
	return err
}

func verifyStandingRoots(ctx context.Context, q db.DBTX, projectID string, auth Authority, conditions []awaitstore.Condition, gate *awaitstore.Condition) error {
	if gate == nil && !hasStandingSourceCondition(conditions) {
		return nil
	}
	current, err := ProjectAuthority(ctx, q, projectID)
	if err != nil {
		return err
	}
	if !current.Covers(auth, conditions, gate) {
		return &ValidationError{Code: policycode.WatchConditionInvalid, Field: "root", Message: "the selected project folder is no longer available"}
	}
	return nil
}

func (e *StandingEngine) verifyCapture(ctx context.Context, q db.DBTX, actor string, in preparedStandingInput) error {
	if err := requireActor(ctx, q, in.ProjectID, actor, ""); err != nil {
		return err
	}
	return verifyStandingBindings(ctx, q, in)
}

func verifyStandingBindings(ctx context.Context, q db.DBTX, in preparedStandingInput) error {
	if err := verifyStandingRoots(ctx, q, in.ProjectID, in.Authority, in.Conditions, in.Gate); err != nil {
		return err
	}
	return verifyNewChatRoot(ctx, q, in.ProjectID, in.Target)
}

func authorizeStandingUse(ctx context.Context, e *StandingEngine, sw StandingWatch) (bool, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var revision int
	err = tx.QueryRowContext(ctx, `SELECT revision FROM watch_registrations WHERE watch_id=? AND project_id=? AND owner_kind='person' AND owner_person_id=? AND state IN ('enabled','paused')`, sw.WatchID, sw.ProjectID, sw.OwnerPersonID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) || err == nil && sw.Revision != revision {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reason, err := standingAccessLoss(ctx, tx, sw)
	if err != nil || reason == "" {
		return err == nil, err
	}
	return false, suspendStandingTx(ctx, e, tx, sw, reason)
}

func standingAccessLoss(ctx context.Context, q db.DBTX, sw StandingWatch) (string, error) {
	ok, err := PersonAccess(ctx, q, sw.ProjectID, sw.OwnerPersonID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "owner_access_revoked", nil
	}
	var invalid *ValidationError
	if err := verifyStandingRoots(ctx, q, sw.ProjectID, sw.Authority, sw.Conditions, sw.Gate); err != nil {
		if errors.As(err, &invalid) {
			return "source_unavailable", nil
		}
		return "", err
	}
	if err := verifyNewChatRoot(ctx, q, sw.ProjectID, sw.Target); err != nil {
		if errors.As(err, &invalid) {
			return "target_unavailable", nil
		}
		return "", err
	}
	return "", nil
}

func suspendStandingTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, reason string) error {
	state, notice := StatePaused, NoticeStandingWatchPaused
	if reason == "owner_access_revoked" {
		state, notice = StateDisabled, NoticeStandingWatchDisabled
	}
	now := e.store.clock.Now().UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET state=?,state_reason=?,revision=revision+1,updated_at=? WHERE watch_id=? AND project_id=? AND owner_kind='person' AND owner_person_id=? AND revision=? AND state IN ('enabled','paused')`, state, reason, now, sw.WatchID, sw.ProjectID, sw.OwnerPersonID, sw.Revision)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	ids, err := cancelPendingAndQueuedRunsTx(ctx, tx, sw.WatchID, now)
	if err != nil {
		return err
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch.updated", sw.ProjectID, "", sw.WatchID, "", sw.Revision+1); err != nil {
		return err
	}
	for _, id := range ids {
		if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, "", sw.WatchID, id, sw.Revision+1); err != nil {
			return err
		}
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	if len(ids) > 0 {
		e.notifyRunCapacity(sw.ProjectID)
	}
	retireWatchRuntime(e.store, sw.WatchID)
	emitStandingNotice(ctx, e, sw.ProjectID, sw.WatchID, sw.Name, notice, reason, false)
	return nil
}
