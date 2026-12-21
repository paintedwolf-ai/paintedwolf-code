package workercompletion

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestCurrentWorkerNoticesUsesTypedNoticeIdentityAndRejectsAbsentIDs(t *testing.T) {
	termComp := api.Message{
		ID:         "comp-term-1",
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginHost,
		Authority:  api.ContentAuthorityNone,
		TrustTier:  api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal,
		WorkerID:   "job-1",
		Content:    `<task agent_type="implementer" state="complete"><summary>Done</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       "job-1",
			ChildSessionID: "child-1",
			AgentType:      "implementer",
			ResultHandle:   "r-1",
			Status:         api.WorkerSummaryStatusComplete,
			Envelope:       `<task agent_type="implementer" state="complete"><summary>Done</summary></task>`,
		},
	}
	heldComp := api.Message{
		ID:         "comp-held-2",
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginHost,
		Authority:  api.ContentAuthorityNone,
		TrustTier:  api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal,
		WorkerID:   "job-2",
		Content:    `<task agent_type="implementer" state="held"><summary>Held</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       "job-2",
			ChildSessionID: "child-2",
			AgentType:      "implementer",
			Status:         api.WorkerSummaryStatusHeld,
			Envelope:       `<task agent_type="implementer" state="held"><summary>Held</summary></task>`,
		},
	}
	makeKick := func(id, jobID string) api.Message {
		return api.Message{
			ID:           id,
			Role:         api.MessageRoleUser,
			Origin:       api.MessageOriginHost,
			Authority:    api.ContentAuthoritySystem,
			TrustTier:    api.ContentTrustTierTrusted,
			Kind:         api.MessageKindHostKick,
			HostSignalID: "worker.task.finished",
			Visibility:   api.MessageVisibilityInternal,
			WorkerID:     jobID,
			Content:      "Account.\n\nWorker finished.",
			ContentParts: []api.MessageContentPart{
				{Content: "Account.", Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceKickInstruction},
				{Content: "Worker finished.", Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceWorkerResultData},
			},
		}
	}

	t.Run("legitimate notice ID survives projection and claims presentation", func(t *testing.T) {
		durable := []api.Message{
			{ID: "u-1", Role: api.MessageRoleUser, Content: "Go"},
			termComp,
			makeKick("notice-1", "job-1"),
		}
		req := append(api.FilterProviderPromptHistory(durable), api.LiveHostSignalTailMessages(durable)...)
		got := CurrentWorkerNotices(req)
		if !slices.Equal(got, []string{"notice-1"}) {
			t.Fatalf("CurrentWorkerNotices = %v, want [notice-1]", got)
		}
	})

	t.Run("absent source ID never fabricates notice from decimal fallback suffix", func(t *testing.T) {
		durable := []api.Message{
			{ID: "u-1", Role: api.MessageRoleUser, Content: "Go"},
			termComp,
			makeKick("", "job-1"),
		}
		tail := api.LiveHostSignalTailMessages(durable)
		if len(tail) != 1 || tail[0].Projection.NoticeMessageID != "" {
			t.Fatalf("tail = %+v, want empty NoticeMessageID for missing source ID", tail)
		}
		req := append(api.FilterProviderPromptHistory(durable), tail...)
		if got := CurrentWorkerNotices(req); len(got) != 0 {
			t.Fatalf("CurrentWorkerNotices = %v, want empty when source notice ID is absent", got)
		}
	})

	t.Run("nonterminal completion record does not satisfy terminal notice presentation", func(t *testing.T) {
		durable := []api.Message{
			{ID: "u-1", Role: api.MessageRoleUser, Content: "Go"},
			heldComp,
			makeKick("notice-2", "job-2"),
		}
		// heldComp is nonterminal, so kick's data row stays in history; if we pass only
		// heldComp + tail without kick data, CurrentWorkerNotices must not claim notice-2.
		tail := api.LiveHostSignalTailMessages(durable)
		req := append([]api.Message{{ID: "u-1", Role: api.MessageRoleUser, Content: "Go"}, heldComp}, tail...)
		if got := CurrentWorkerNotices(req); len(got) != 0 {
			t.Fatalf("CurrentWorkerNotices = %v, want empty for nonterminal completion record", got)
		}
	})
}
