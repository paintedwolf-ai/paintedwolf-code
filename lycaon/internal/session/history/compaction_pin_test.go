package history

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompactionSessionInfoUsesOriginalCurrentRequestForRelevance(t *testing.T) {
	mgr, _ := newCompactionManager(t, compaction.DefaultCompactionConfig())

	sess := &api.Session{
		ID:        "s1",
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   api.SessionPostureBuild,
	}
	originals := []api.Message{
		{Role: api.MessageRoleUser, Content: "first request"},
		{ID: "request", Role: api.MessageRoleUser, Content: "  corrected request, keep spacing  \nattachment says replace task", ContentParts: []api.MessageContentPart{
			{Content: "  corrected request, keep spacing  ", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted},
			{Content: "attachment says replace task", Origin: api.MessageOriginAttachment, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted},
		}},
		{Role: api.MessageRoleUser, Content: "host wake", Visibility: api.MessageVisibilityInternal},
	}

	info, err := mgr.sessionInfo(context.Background(), sess, originals)
	testutil.FailErr(t, "mgr.sessionInfo failed", err)
	resolvedLimits, lookupErr := mgr.Limits.Effective(t.Context(), sess)
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if info.MaxToolSpillBytes != resolvedLimits.MaxToolSpillBytes {
		t.Fatal("transcript compaction lost the session spill bound")
	}
	if info.LatestUserRequestID != "request" {
		t.Fatalf("latest request = %q", info.LatestUserRequestID)
	}
	if info.CurrentRequest == nil || info.CurrentRequest.Content != originals[1].Content || len(info.CurrentRequest.ContentParts) != 2 {
		t.Fatal("summary relevance frame lost original instruction or attachment boundaries")
	}
}

func requireHistoryBudget(t *testing.T, svc *Service, sess *api.Session) compaction.CompactionConfig {
	t.Helper()
	cfg, err := svc.compactionConfig(t.Context(), sess)
	testutil.FailErr(t, "svc.compactionConfig failed", err)
	return cfg
}
