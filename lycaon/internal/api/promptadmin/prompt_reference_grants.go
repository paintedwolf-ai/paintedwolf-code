package promptadmin

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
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
	root := strings.TrimSpace(sessiontree.RootID(ctx, s.SessionQueries, sessionID))
	if root == "" {
		root = strings.TrimSpace(sessionID)
	}
	var installed []string
	for _, part := range parts {
		if part.ReferenceKind != wire.MessageReferenceKindExternalFile && part.ReferenceKind != wire.MessageReferenceKindExternalFolder {
			continue
		}
		if confine.ControlPlaneTree(part.Path) {
			continue
		}
		if s.Gate == nil {
			s.revokePromptGrants(installed)
			return nil, fmt.Errorf("external reference authority is unavailable")
		}
		if root == "" || !filepath.IsAbs(part.Path) {
			s.revokePromptGrants(installed)
			return nil, fmt.Errorf("granted path authority is incomplete")
		}
		canonical := pathgrant.Canonical(part.Path)
		if canonical == "" {
			s.revokePromptGrants(installed)
			return nil, fmt.Errorf("granted path authority is incomplete")
		}
		tree := part.ReferenceKind == wire.MessageReferenceKindExternalFolder
		id := "grant_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("prompt-drop:"+root+":"+operationID+":"+string(part.ReferenceKind)+":"+canonical)).String()
		coverage := "writes to `" + canonical + "`"
		if tree {
			coverage = "writes within `" + canonical + "`"
		}
		added, err := s.Gate.ApplyGrant(hitl.ApprovalGrant{
			ID:            id,
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: root,
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  canonical,
				Path:     &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: tree},
			},
			Title:            hitl.TitleAllowForThisChat,
			Coverage:         coverage,
			GrantedAt:        time.Now().UTC(),
			ExpiresWhen:      hitl.ExpiresWhenChatDeleted,
			ReaskWhen:        "the chat is deleted or this approval is revoked",
			Source:           "attachment",
			OwnerOperationID: operationID,
		})
		if err != nil {
			s.revokePromptGrants(installed)
			return nil, err
		}
		if added {
			installed = append(installed, id)
		}
	}
	return installed, nil
}

func (s *Submission) revokePromptGrants(ids []string) {
	if s.Gate == nil {
		return
	}
	for _, id := range ids {
		_, _ = s.Gate.RevokeGrant(id)
	}
}
