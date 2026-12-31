package hitl

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ApprovalAuthorityInstaller applies one approval option.
type ApprovalAuthorityInstaller interface {
	InstallApprovalOption(ctx context.Context, checkpointID string, option ApprovalOption) (rollback func(), err error)
}

type approvalAuthorityRecovery interface {
	RollbackApprovalOption(ctx context.Context, checkpointID string, option ApprovalOption) error
}

// SetNativeAuthorityAdmission wires the aggregate state ledger that admits
// restoring native authority for resolution, recovery and chat grant replay.
func (m *ApprovalAuthority) SetNativeAuthorityAdmission(state toolcontract.ReviewStateAdmission) {
	if m != nil {
		m.nativeAdmission = state
	}
}

type unavailableSocketIntentRestorer interface {
	RestoreUnavailableSocketIntent(context.Context, ChatGrant) error
}

// SetApprovalAuthorityInstaller wires the one authority mutation boundary.
func (m *ApprovalAuthority) SetApprovalAuthorityInstaller(installer ApprovalAuthorityInstaller) {
	if m != nil {
		m.authorityInstaller = installer
	}
}

// ApprovalResolver says how the deciding person settles an approval. Its
// constructors are the whole vocabulary.
type ApprovalResolver struct {
	// proof is the deciding person's signed presence, required to release
	// values they hold.
	proof *presence.Proof
	// pathRungs selects one rung per entry in plan.PathSubjects.
	pathRungs []int
	// exactPaths answers every path subject at its exact path, the narrowest
	// rung, when no rungs were chosen.
	exactPaths bool
}

// HumanApproval resolves as the deciding person.
func HumanApproval() ApprovalResolver { return ApprovalResolver{} }

// AttestedApproval resolves as the deciding person with their verified
// presence, which a plan releasing held values requires.
func AttestedApproval(proof presence.Proof) ApprovalResolver { return ApprovalResolver{proof: &proof} }

// WithPathRungs attaches the chosen path_rungs for a path_access plan.
func (r ApprovalResolver) WithPathRungs(rungs []int) ApprovalResolver {
	r.pathRungs = append([]int(nil), rungs...)
	return r
}

// grantedBy stamps each grant the option installs with its approver, so the
// grant names them after the checkpoint's chat is gone.
func (o ApprovalOption) grantedBy(resolution Resolution) ApprovalOption {
	authority := make([]ApprovalAuthorityDelta, len(o.Authority))
	for i, delta := range o.Authority {
		if delta.Grant != nil {
			grant := *delta.Grant
			grant.GrantedByPersonID = resolution.PersonID
			grant.GrantedByPolicy = resolution.Policy
			delta.Grant = &grant
		}
		authority[i] = delta
	}
	o.Authority = authority
	return o
}

// ResolveApprovalOption installs authority before committing the checkpoint
// as the deciding person, granting any path at its exact path.
// A failed commit rolls back the installed authority.
func (m *ApprovalAuthority) ResolveApprovalOption(ctx context.Context, sessionID, checkpointID, optionID string) (*CheckpointResponse, error) {
	resolver := HumanApproval()
	resolver.exactPaths = true
	return m.ResolveApprovalOptionBy(ctx, sessionID, checkpointID, optionID, resolver)
}

// ResolveApprovalOptionBy installs authority before committing the checkpoint as the given resolver.
func (m *ApprovalAuthority) ResolveApprovalOptionBy(ctx context.Context, sessionID, checkpointID, optionID string, resolver ApprovalResolver) (*CheckpointResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.sessions.admission != nil {
		var response *CheckpointResponse
		err := m.sessions.admission(ctx, sessionID, func() error {
			var resolveErr error
			response, resolveErr = m.resolveApprovalOptionAdmitted(ctx, sessionID, checkpointID, optionID, resolver)
			return resolveErr
		})
		return response, err
	}
	return m.resolveApprovalOptionAdmitted(ctx, sessionID, checkpointID, optionID, resolver)
}

func (m *ApprovalAuthority) resolveApprovalOptionAdmitted(ctx context.Context, sessionID, checkpointID, optionID string, resolver ApprovalResolver) (*CheckpointResponse, error) {
	releaseAuthority := m.LockApprovalAuthority()
	defer releaseAuthority()

	unlock := m.checkpoints.LockResolution(checkpointID)
	defer unlock()

	row, err := m.store.Get(ctx, checkpointID)
	if err != nil {
		return nil, err
	}
	if row.SessionID != sessionID {
		return nil, ErrCheckpointNotFound
	}
	if row.Kind != api.CheckpointKindToolApproval {
		return nil, ErrCheckpointKindMismatch
	}
	if row.Status != api.CheckpointStatusPending {
		if row.Status == api.CheckpointStatusApproved && row.Result != nil && row.Result.OptionID == optionID {
			rungs := resolver.pathRungs
			if resolver.exactPaths && rungs == nil {
				if raw, ok := row.Payload["approval_plan"].(map[string]any); ok {
					if plan, err := approvalPlanFromMap(raw); err == nil && len(plan.PathSubjects) > 0 {
						rungs = make([]int, len(plan.PathSubjects))
					}
				}
			}
			if slices.Equal(row.Result.PathRungs, rungs) {
				return storedToCheckpointResponse(row), nil
			}
		}
		return nil, ErrCheckpointNotPending
	}
	raw, _ := row.Payload["approval_plan"].(map[string]any)
	plan, err := approvalPlanFromMap(raw)
	if err != nil {
		return nil, fmt.Errorf("approval plan: %w", err)
	}
	display, ok := plan.Option(optionID)
	if !ok {
		return nil, ErrApprovalOptionNotFound
	}
	if display.Disabled {
		return nil, ErrApprovalOptionUnavailable
	}
	if resolver.exactPaths && resolver.pathRungs == nil {
		resolver.pathRungs = make([]int, len(plan.PathSubjects))
	}
	// Validate path_rungs (I9) before preparing or installing any authority.
	if _, err := materializePathRungs(plan, display, resolver.pathRungs); err != nil {
		return nil, err
	}

	if m.authorityInstaller == nil {
		return nil, fmt.Errorf("approval authority installer is not configured")
	}
	resolution, err := personResolution(ctx)
	if err != nil {
		return nil, err
	}
	option, approved, releaseAuthority, err := approvedOption(ctx, m.store, m.nativeAdmission, *row, plan, display, resolution)
	if err != nil {
		return nil, err
	}
	defer releaseAuthority()
	if len(plan.PathSubjects) > 0 {
		if option, err = materializePathRungs(plan, option, resolver.pathRungs); err != nil {
			return nil, err
		}
		if approved.display, err = materializePathRungs(plan, approved.display, resolver.pathRungs); err != nil {
			return nil, err
		}
	}
	// Restored approval history cannot reconstruct a lost live capability.
	owners, err := acquireApprovalSocketOwners(&ApprovalPlan{Options: []ApprovalOption{option}})
	if err != nil {
		return nil, err
	}
	defer closeApprovalSocketOwners(owners)

	now := time.Now().UTC()
	var opened *presence.Unlock
	if plan.releasesHeld(option) {
		if opened, err = m.presence.heldAnswer(sessionID, checkpointID, *plan, option, resolver, resolution); err != nil {
			return nil, err
		}
	}
	if err := m.store.prepareApprovalOperation(ctx, checkpointID, sessionID, approved); err != nil {
		return nil, fmt.Errorf("prepare approval authority: %w", err)
	}

	result := approvedDecision(plan, option, resolver.pathRungs)
	sealed := *row
	sealed.Status = api.CheckpointStatusApproved
	sealed.Result = result
	sealed.ResolvedAt = &now
	sealed.Resolution = &resolution
	seal := func(tx *sql.Tx) error {
		if err := m.authzRecorder.AppendApprovalGateTx(ctx, tx, approvalRecordInput(sealed, api.CheckpointStatusApproved)); err != nil {
			return err
		}
		if err := recordChatGrantsTx(ctx, tx, checkpointID, option, approved, now); err != nil {
			return err
		}
		if opened != nil {
			if err := m.presence.RecordUnlockTx(ctx, tx, plan.Held.ProjectID, *opened); err != nil {
				return err
			}
		}
		return m.sealDetectionResolvedTx(ctx, tx, sealed, api.CheckpointStatusApproved)
	}
	rollbackAuthority, err := m.authorityInstaller.InstallApprovalOption(ctx, checkpointID, option)
	if err != nil {
		_ = m.store.rollbackApprovalOperation(context.WithoutCancel(ctx), checkpointID)
		return nil, fmt.Errorf("install approved authority: %w", err)
	}
	viaOutbox, err := m.store.commitApprovalOperation(ctx, *row, result, now, resolution, seal)
	if err != nil {
		if rollbackAuthority != nil {
			rollbackAuthority()
		}
		_ = m.store.rollbackApprovalOperation(context.WithoutCancel(ctx), checkpointID)
		return nil, err
	}
	// The chat unlocks only after the approval commits.
	if opened != nil {
		m.presence.CommitUnlock(ctx, *opened, checkpointID)
	}
	row.Status = api.CheckpointStatusApproved
	row.Result = result
	row.ResolvedAt = &now
	row.Resolution = &resolution
	m.checkpoints.announceResolved(ctx, *row, viaOutbox)
	m.notifyToolApprovalTerminal(*row, api.CheckpointStatusApproved)
	observeApprovalResolutionWEA(sessionID, checkpointID, plan, option, result)
	return storedToCheckpointResponse(row), nil
}

// approvedDecision records what approving the option decided and granted.
func approvedDecision(plan *ApprovalPlan, option ApprovalOption, pathRungs []int) *DecisionResult {
	result := &DecisionResult{Approved: plan.OptionContinues(option), OptionID: option.ID}
	if len(plan.PathSubjects) > 0 {
		result.PathRungs = append([]int(nil), pathRungs...)
	}
	if option.DecisionAction == ApprovalOptionRedact {
		result.RedactSecrets = true
	}
	if option.DecisionAction == ApprovalOptionTrack {
		result.TrackSecrets = true
	}
	seenGrantIDs := map[string]struct{}{}
	for _, delta := range option.Authority {
		id := ""
		if delta.Grant != nil {
			id = delta.Grant.ID
		} else if delta.AskQuiet != nil {
			id = delta.AskQuiet.ID
		}
		if id == "" {
			continue
		}
		if _, seen := seenGrantIDs[id]; !seen {
			result.GrantIDs = append(result.GrantIDs, id)
			seenGrantIDs[id] = struct{}{}
		}
		if result.GrantScope == "" {
			result.GrantScope = option.Scope
			result.GrantTitle = option.Title
		}
	}
	return result
}

// RecoverApprovalOperations rolls back authority installed without a committed checkpoint.
func (m *ApprovalAuthority) RecoverApprovalOperations(ctx context.Context) error {
	release := m.LockApprovalAuthority()
	defer release()
	return m.store.eachPreparedApprovalOperation(ctx, m.nativeAdmission, func(op preparedApprovalOperation) error {
		recovery, ok := m.authorityInstaller.(approvalAuthorityRecovery)
		if !ok {
			return fmt.Errorf("approval authority recovery is not configured")
		}
		if err := recovery.RollbackApprovalOption(ctx, op.CheckpointID, op.Option); err != nil {
			return err
		}
		return m.store.rollbackApprovalOperation(ctx, op.CheckpointID)
	})
}

type ApprovalAuthority struct {
	store                  approvalAuthorityStore
	authzRecorder          AuthzRecorder
	authorityMutation      sync.Mutex
	authorityInstaller     ApprovalAuthorityInstaller
	checkpoints            checkpointSettlement
	sessions               *SessionCoupling
	presence               heldPresence
	onToolApprovalTerminal func(string, string, string, api.CheckpointStatus)
	onToolApprovalRestored func(StoredCheckpoint)
	// nativeAdmission is the host aggregate ledger that admits restoring native
	// authority; without it, native rows refuse rather than fall back.
	nativeAdmission toolcontract.ReviewStateAdmission
}

type approvalAuthorityStore interface {
	Get(context.Context, string) (*StoredCheckpoint, error)
	prepareApprovalOperation(context.Context, string, string, approvedAuthority) error
	commitApprovalOperation(context.Context, StoredCheckpoint, *DecisionResult, time.Time, Resolution, func(*sql.Tx) error) (bool, error)
	rollbackApprovalOperation(context.Context, string) error
	eachPreparedApprovalOperation(context.Context, toolcontract.ReviewStateAdmission, func(preparedApprovalOperation) error) error
	eachChatGrant(context.Context, toolcontract.ReviewStateAdmission, time.Time, func(ChatGrant) error) error
	recordChatGrant(context.Context, db.UpsertChatGrantParams) error
	forgetChatGrant(context.Context, string) (bool, error)
	nativeAuthority() nativeAuthorityReader
}

type heldPresence interface {
	heldAnswer(string, string, ApprovalPlan, ApprovalOption, ApprovalResolver, Resolution) (*presence.Unlock, error)
	RecordUnlockTx(context.Context, *sql.Tx, string, presence.Unlock) error
	CommitUnlock(context.Context, presence.Unlock, string)
}

type AuthzRecorder interface {
	authzledger.Recorder
	authzledger.TransactionalRecorder
}
