package capabilityadmin

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// InstallApprovalOption rolls back applied deltas if installation fails.
func (s *Installation) InstallApprovalOption(ctx context.Context, checkpointID string, option hitl.ApprovalOption) (func(), error) {
	if s.authorityMu != nil {
		s.authorityMu.Lock()
		defer s.authorityMu.Unlock()
	}
	rollbacks := make([]func(), 0, len(option.Authority))
	rollbackAll := func() {
		for i := len(rollbacks) - 1; i >= 0; i-- {
			rollbacks[i]()
		}
	}
	for _, delta := range option.Authority {
		if delta.Grant != nil {
			if err := hitl.ValidateElevatedEffects(delta.Grant.ElevatedEffects); err != nil {
				rollbackAll()
				return nil, err
			}
		}
		if delta.AskQuiet != nil {
			if err := hitl.ValidateElevatedEffects(delta.AskQuiet.ElevatedEffects); err != nil {
				rollbackAll()
				return nil, err
			}
		}
		rollback, err := s.installApprovalDelta(ctx, checkpointID, delta)
		if err != nil {
			rollbackAll()
			return nil, err
		}
		if rollback != nil {
			rollbacks = append(rollbacks, rollback)
		}
	}
	return rollbackAll, nil
}

func (s *Installation) installApprovalDelta(ctx context.Context, checkpointID string, delta hitl.ApprovalAuthorityDelta) (func(), error) {
	if !delta.Kind.Valid() {
		return nil, fmt.Errorf("unsupported approval authority delta %q", delta.Kind)
	}
	switch delta.Kind {
	case hitl.AuthorityCurrentAction:
		return nil, nil
	case hitl.AuthorityGrant:
		if delta.Grant == nil {
			return nil, fmt.Errorf("approval grant is missing")
		}
		grant := *delta.Grant
		grant.OwnerOperationID = checkpointID
		if grant.TTLSeconds == 0 && delta.TTLSeconds > 0 {
			grant.TTLSeconds = delta.TTLSeconds
		}
		var undoEntries func()
		ops := defaultPathAccessOps(s.pathOps)
		if len(delta.CreateDirectories) > 0 {
			if grant.Predicate.Path == nil || grant.Predicate.Path.Access != pathgrant.AccessWrite {
				return nil, fmt.Errorf("creation requires a write path predicate")
			}
			for _, existing := range s.Gate.ListGrants(grant.ChatSessionID) {
				if existing.ID == grant.ID && existing.Predicate.Path != nil &&
					existing.Predicate.Path.Path == grant.Predicate.Path.Path &&
					existing.Predicate.Path.Access == grant.Predicate.Path.Access &&
					existing.Predicate.Path.Tree == grant.Predicate.Path.Tree {
					return nil, nil
				}
			}
			createdIDs, createdFiles, undo, err := realizeApprovedCreations(ctx, delta.CreateDirectories, []string{grant.Predicate.Path.Path}, ops)
			if err != nil {
				return nil, err
			}
			undoEntries = undo
			if id := createdIDs[grant.Predicate.Path.Path]; id != "" {
				if !createdFiles[grant.Predicate.Path.Path] {
					grant.DirectoryIdentity = id
				}
			} else if !createdFiles[grant.Predicate.Path.Path] && !hitl.RestoringChatGrant(ctx) {
				expectedID := delta.CheckedPathIdentities[grant.Predicate.Path.Path]
				if expectedID != "" || delta.RequireCheckedPathIdentity {
					verifiedID, err := revalidateCheckedPath(grant.Predicate.Path.Path, grant.Predicate.Path.Tree, expectedID, ops)
					if err != nil {
						undoEntries()
						return nil, err
					}
					if grant.Predicate.Path.Tree && verifiedID != "" {
						grant.DirectoryIdentity = verifiedID
					}
				}
			}
		} else if grant.Predicate.Path != nil && !hitl.RestoringChatGrant(ctx) {
			expectedID := delta.CheckedPathIdentities[grant.Predicate.Path.Path]
			if expectedID != "" || delta.RequireCheckedPathIdentity {
				verifiedID, err := revalidateCheckedPath(grant.Predicate.Path.Path, grant.Predicate.Path.Tree, expectedID, ops)
				if err != nil {
					return nil, err
				}
				if grant.Predicate.Path.Tree && verifiedID != "" {
					grant.DirectoryIdentity = verifiedID
				}
			}
		}
		if !grant.Unavailable && len(grant.SocketTargets()) > 0 {
			for _, target := range grant.SocketTargets() {
				if err := confine.RevalidateSocketGrant(confine.SocketGrant{
					ApprovedPath: target.ApprovedPath, ResolvedPath: target.ResolvedPath, Binding: target.Binding,
				}); err != nil {
					if undoEntries != nil {
						undoEntries()
					}
					return nil, err
				}
			}
		}
		created, err := s.Gate.ApplyGrant(grant)
		if err != nil {
			if undoEntries != nil {
				undoEntries()
			}
			return nil, err
		}
		if !created {
			if undoEntries != nil {
				undoEntries()
			}
			return nil, nil
		}
		id := grant.ID
		return func() {
			_, _ = s.Gate.RevokeGrantInstalledBy(id, checkpointID)
			if undoEntries != nil {
				undoEntries()
			}
		}, nil
	case hitl.AuthorityTrustDestination:
		if s.LLMService == nil || delta.TrustDestination == nil {
			return nil, fmt.Errorf("provider trust authority is not configured")
		}
		trust := *delta.TrustDestination
		changed, err := s.LLMService.TrustProviderForSecrets(ctx, trust.ProviderID, trust.DestinationID, checkpointID)
		if err != nil {
			return nil, err
		}
		if !changed {
			return nil, nil
		}
		return func() {
			_, _ = s.LLMService.WithdrawProviderSecretTrust(context.WithoutCancel(ctx), trust.ProviderID, trust.DestinationID, checkpointID)
		}, nil
	case hitl.AuthorityAskQuiet:
		if delta.AskQuiet == nil {
			return nil, fmt.Errorf("ask-quiet record is missing")
		}
		installed, created := s.Gate.PutAskQuiet(hitl.AskQuiet{
			ID:               delta.AskQuiet.ID,
			ElevatedEffects:  delta.AskQuiet.ElevatedEffects,
			OwnerOperationID: checkpointID,
			ChatSessionID:    delta.ChatSessionID,
			Key:              delta.AskQuiet.Key,
			Label:            delta.AskQuiet.Label,
		}, delta.TTLSeconds)
		if !created {
			return nil, nil
		}
		id := installed.ID
		return func() { _ = s.Gate.RevokeAskQuietInstalledBy(id, checkpointID) }, nil
	default:
		return nil, fmt.Errorf("unsupported approval authority delta %q", delta.Kind)
	}
}

// RollbackApprovalOption revokes every authority delta in reverse order.
func (s *Installation) RollbackApprovalOption(ctx context.Context, checkpointID string, option hitl.ApprovalOption) error {
	for i := len(option.Authority) - 1; i >= 0; i-- {
		delta := option.Authority[i]
		if !delta.Kind.Valid() {
			return fmt.Errorf("unsupported approval authority delta %q", delta.Kind)
		}
		switch delta.Kind {
		case hitl.AuthorityCurrentAction:
		case hitl.AuthorityGrant:
			if delta.Grant != nil {
				_, _ = s.Gate.RevokeGrantInstalledBy(delta.Grant.ID, checkpointID)
			}
		case hitl.AuthorityAskQuiet:
			if delta.AskQuiet != nil {
				s.Gate.RevokeAskQuietInstalledBy(delta.AskQuiet.ID, checkpointID)
			}
		case hitl.AuthorityTrustDestination:
			if s.LLMService != nil && delta.TrustDestination != nil {
				if _, err := s.LLMService.WithdrawProviderSecretTrust(ctx, delta.TrustDestination.ProviderID, delta.TrustDestination.DestinationID, checkpointID); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("unsupported approval authority delta %q", delta.Kind)
		}
	}
	return nil
}
