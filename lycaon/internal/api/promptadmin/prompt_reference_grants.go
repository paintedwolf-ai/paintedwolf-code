package promptadmin

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Each submission owns its grants so a refused admission can revoke only its own access.
func (s *Submission) grantPromptReferences(ctx context.Context, sessionID, operationID string, parts []wire.MessageContentPart) ([]string, error) {
	var root string
	var installed []string
	for _, part := range parts {
		if part.ReferenceKind != wire.MessageReferenceKindExternalFile && part.ReferenceKind != wire.MessageReferenceKindExternalFolder {
			continue
		}
		if confine.ControlPlaneTree(part.Path) {
			continue
		}
		if s.Gate == nil {
			s.revokePromptGrants(ctx, installed)
			return nil, fmt.Errorf("external reference authority is unavailable")
		}
		if root == "" {
			var err error
			root, err = sessiontree.RootOf(ctx, s.SessionQueries, sessionID)
			if err != nil {
				return nil, err
			}
		}
		canonical := pathgrant.Canonical(part.Path)
		if canonical == "" {
			s.revokePromptGrants(ctx, installed)
			return nil, fmt.Errorf("external reference path authority is incomplete")
		}
		isDir := part.ReferenceKind == wire.MessageReferenceKindExternalFolder
		id := "grant_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("prompt-drop:"+root+":"+operationID+":"+string(part.ReferenceKind)+":"+part.Path)).String()
		coverage := "writes to `" + canonical + "`"
		if isDir {
			coverage = "writes within `" + canonical + "`"
		}
		grant := hitl.ApprovalGrant{
			ID:            id,
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: root,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  canonical,
				Path: &pathgrant.Path{
					Path:   canonical,
					Access: pathgrant.AccessWrite,
					Tree:   isDir,
				},
			},
			Title:            hitl.TitleAllowForThisChat,
			Coverage:         coverage,
			GrantedAt:        time.Now().UTC(),
			ExpiresWhen:      hitl.ExpiresWhenChatDeleted,
			ReaskWhen:        "a different external path is attached",
			Source:           "prompt_reference",
			OwnerOperationID: operationID,
		}
		added, err := s.Gate.ApplyGrant(grant)
		if err != nil {
			s.revokePromptGrants(ctx, installed)
			return nil, err
		}
		if added {
			if s.ChatGrants != nil {
				if err := s.ChatGrants.RecordChatGrant(ctx, operationID, grant); err != nil {
					_, _ = s.Gate.RevokeGrant(id)
					s.revokePromptGrants(ctx, installed)
					return nil, err
				}
			}
			installed = append(installed, id)
		}
	}
	return installed, nil
}

func (s *Submission) revokePromptGrants(ctx context.Context, ids []string) {
	for _, id := range ids {
		if s.Gate != nil {
			_, _ = s.Gate.RevokeGrant(id)
		}
		if s.ChatGrants != nil {
			_, _ = s.ChatGrants.ForgetChatGrant(ctx, id)
		}
	}
}
