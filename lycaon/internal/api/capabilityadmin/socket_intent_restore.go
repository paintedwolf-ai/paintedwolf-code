package capabilityadmin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
)

// ErrSocketIntentAnotherChat reports that a saved socket intent's grant ID is already held by another chat session.
var ErrSocketIntentAnotherChat = errors.New("saved socket intent belongs to another chat")

// RestoreUnavailableSocketIntent restores reviewable history into the gate store without live grants.
func (s *Installation) RestoreUnavailableSocketIntent(ctx context.Context, saved hitl.ChatGrant) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	store, ok := s.Gate.(hitl.CapabilityGrantStore)
	if !ok || store == nil {
		return fmt.Errorf("approval gate %T does not implement CapabilityGrantStore", s.Gate)
	}
	delta := saved.Delta
	if delta.Grant == nil || saved.ID == "" {
		return fmt.Errorf("saved socket intent is invalid")
	}
	var targets []hitl.ApprovalSocketTarget
	var chatSessionID string
	switch delta.Kind {
	case hitl.AuthorityGenericGrant:
		targets = delta.Grant.SocketTargets()
		chatSessionID = strings.TrimSpace(delta.Grant.ChatSessionID)
		if chatSessionID == "" {
			chatSessionID = strings.TrimSpace(delta.ChatSession())
		}
	case hitl.AuthoritySocketChat:
		targets = delta.Sockets
		chatSessionID = strings.TrimSpace(delta.ChatSession())
	default:
		return fmt.Errorf("saved socket intent is invalid")
	}
	if chatSessionID == "" || len(targets) == 0 {
		return fmt.Errorf("saved socket intent is invalid")
	}
	if s.authorityMu != nil {
		s.authorityMu.Lock()
		defer s.authorityMu.Unlock()
	}
	if existing, exists := store.FindGrantByID(saved.ID); exists && existing.ChatSessionID != chatSessionID {
		return ErrSocketIntentAnotherChat
	}
	grant := *delta.Grant
	grant.ID = saved.ID
	grant.Scope = hitl.ApprovalGrantScopeChat
	grant.ChatSessionID = chatSessionID
	grant.ExpiresAt = saved.ExpiresAt
	grant.OwnerOperationID = saved.CheckpointID
	if grant.Source == "" {
		grant.Source = "checkpoint"
	}
	subj := &hitl.SocketSubject{Targets: targets}
	grant.Predicate = hitl.ApprovalGrantPredicate{
		Category: hitl.ApprovalGrantCategorySocketPath,
		Pattern:  subj.Pattern(),
		Socket:   subj,
	}
	if len(targets) == 1 {
		grant.ApprovedPath = targets[0].ApprovedPath
		grant.ResolvedPath = targets[0].ResolvedPath
		grant.Binding = targets[0].Binding
	}
	unavailable := false
	for _, t := range targets {
		if t.Binding.Mode() != socketref.KernelPathname || socketref.Platform().Command != socketref.KernelPathname {
			unavailable = true
			break
		}
	}
	grant.Unavailable = unavailable
	store.RestoreUnavailableSocketGrant(grant)
	return nil
}
