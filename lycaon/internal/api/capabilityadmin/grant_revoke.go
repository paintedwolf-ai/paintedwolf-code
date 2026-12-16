package capabilityadmin

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/people/personactions"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// revokeGrantByID removes the grant from the gate's unified store and records
// revocation audit rows for socket and direct-IP capabilities.
func (s *Grants) revokeGrantByID(ctx context.Context, id string) (bool, error) {
	store, ok := s.Gate.(hitl.CapabilityGrantStore)
	if !ok || store == nil {
		return false, fmt.Errorf("approval gate %T does not implement CapabilityGrantStore", s.Gate)
	}
	prior, hadPrior := store.FindGrantByID(id)
	stored, err := s.Gate.RevokeGrant(id)
	if err != nil {
		return false, err
	}
	if stored && hadPrior {
		s.recordCapabilityGrantRevoked(ctx, prior)
	}
	return stored, nil
}

func (s *Grants) recordCapabilityGrantRevoked(ctx context.Context, grant hitl.ApprovalGrant) {
	if grant.Scope != hitl.ApprovalGrantScopeChat {
		return
	}
	switch {
	case grant.Predicate.DirectIP != nil:
		if s.AuthzRecorder != nil {
			_ = s.AuthzRecorder.AppendCapabilityRecord(ctx, authzledger.CapabilityRecord{
				SessionID:            grant.ChatSessionID,
				Action:               authzledger.ActionCapabilityRevoked,
				Outcome:              authzledger.OutcomeAllowed,
				ResolvedBy:           authzledger.ResolvedByHuman,
				ResolverPersonID:     requestscope.ContextCaller(ctx).ID,
				Tool:                 "settings",
				AuthorizationSource:  authzledger.AuthorizationSourceHuman,
				Direct:               true,
				DeclaredDestinations: append([]string(nil), grant.Predicate.DirectIP.Lease.DeclaredDestinations...),
			})
		}
	case grant.Predicate.Socket != nil || grant.Predicate.Category == hitl.ApprovalGrantCategorySocketPath:
		for _, t := range grant.SocketTargets() {
			s.recordSocketRevoked(ctx, grant.ChatSessionID, authzledger.CapabilitySocket{
				ApprovedPath: t.ApprovedPath,
				ResolvedPath: t.ResolvedPath,
				Scope:        "chat",
			})
		}
	}
}

// maxBulkRevokeIDs bounds one bulk revoke request; the panel never holds more
// live rows than this.
const maxBulkRevokeIDs = 256

func (s *Grants) HandleRevokeApprovalGrants(w http.ResponseWriter, r *http.Request) {
	var req wire.RevokeApprovalGrantsRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if len(req.IDs) == 0 {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "ids is required")
		return
	}
	if len(req.IDs) > maxBulkRevokeIDs {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "too many ids in one revoke")
		return
	}
	release := s.lockApprovalRevocation()
	defer release()
	results := make([]wire.ApprovalGrantRevokeResult, 0, len(req.IDs))
	for _, raw := range req.IDs {
		outcome := s.revokeApprovalRecord(r.Context(), strings.TrimSpace(raw))
		result := wire.ApprovalGrantRevokeResult{ID: outcome.ID, Revoked: outcome.Disposition == "revoked"}
		if outcome.Disposition == "failed" {
			result.Code = outcome.Code
			result.Message = outcome.Message
		}
		if outcome.Disposition == "already_absent" {
			result.Code = wire.ApiErrorCodeApprovalGrantNotFound
			result.Message = "grant not found"
		}
		results = append(results, result)
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaApprovals, string(llm.SettingsScopeGlobal), "", "updated")
	httpio.WriteJSON(w, http.StatusOK, wire.RevokeApprovalGrantsResponse{Results: results})
}

// revokeApprovalRecord removes persistence first so a failed durable removal
// remains visible and retryable, rather than resurrecting on restart.
func (s *Grants) revokeApprovalRecord(ctx context.Context, id string) wire.ElevatedAccessRevokeResult {
	result := wire.ElevatedAccessRevokeResult{ID: id, Disposition: "failed"}
	if !strings.HasPrefix(id, "grant_") && !hitl.IsQuietRecordID(id) {
		result.Code = wire.ApiErrorCodeInvalidRequest
		result.Message = "invalid grant id"
		return result
	}
	recorded, err := s.forgetChatGrant(ctx, id)
	if err != nil {
		slog.ErrorContext(ctx, "revoke approval record", "grant_id", id, "err", err)
		result.Code = wire.ApiErrorCodeInternalError
		result.Message = "the approval could not be revoked"
		return result
	}
	var found bool
	if hitl.IsQuietRecordID(id) {
		found = s.Gate.RevokeAskQuiet(id)
	} else {
		found, err = s.revokeGrantByID(ctx, id)
	}
	if err != nil {
		slog.ErrorContext(ctx, "revoke approval record", "grant_id", id, "err", err)
		result.Code = wire.ApiErrorCodeInternalError
		result.Message = "the approval could not be revoked"
		return result
	}
	result.Disposition = "already_absent"
	if found || recorded {
		result.Disposition = "revoked"
		personactions.Note(ctx, "revoked_grant_id", id)
	}
	return result
}

// forgetChatGrant removes a revoked chat grant so a restart does not restore it.
func (s *Grants) forgetChatGrant(ctx context.Context, id string) (bool, error) {
	if s.ChatGrants == nil {
		return false, nil
	}
	return s.ChatGrants.ForgetChatGrant(ctx, id)
}

func (s *Grants) recordSocketRevoked(ctx context.Context, chatSessionID string, socket authzledger.CapabilitySocket) {
	if s == nil || s.AuthzRecorder == nil {
		return
	}
	_ = s.AuthzRecorder.AppendCapabilityRecord(ctx, authzledger.CapabilityRecord{
		SessionID:           chatSessionID,
		Action:              authzledger.ActionCapabilityRevoked,
		Outcome:             authzledger.OutcomeAllowed,
		ResolvedBy:          authzledger.ResolvedByHuman,
		ResolverPersonID:    requestscope.ContextCaller(ctx).ID,
		Tool:                "settings",
		AuthorizationSource: authzledger.AuthorizationSourceHuman,
		Sockets:             []authzledger.CapabilitySocket{socket},
	})
}

func (s *Grants) lockApprovalRevocation() func() {
	var releaseLedger func()
	if owner, ok := s.ChatGrants.(interface{ LockApprovalAuthority() func() }); ok {
		releaseLedger = owner.LockApprovalAuthority()
	}
	s.authorityMu.Lock()
	return func() {
		s.authorityMu.Unlock()
		if releaseLedger != nil {
			releaseLedger()
		}
	}
}
