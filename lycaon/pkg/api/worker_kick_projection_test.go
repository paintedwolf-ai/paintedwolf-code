package api

import "testing"

func TestFilterProviderPromptHistoryProjectsHistoricalKicksAndWaitsWithoutMutation(t *testing.T) {
	kickMsg := Message{
		ID:           "kick-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   MessageVisibilityInternal,
		Content:      "instruction body\n\nworker data body",
		ContentParts: []MessageContentPart{
			{
				Content:   "instruction body",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			},
			{
				Content:   "worker data body",
				Origin:    MessageOriginHost,
				Authority: ContentAuthorityNone,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceWorkerResultData,
			},
		},
	}
	waitWake := Message{
		ID:           "wake-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostLoopWake,
		HostSignalID: "loop.wake",
		Visibility:   MessageVisibilityInternal,
		Content:      "Wait ended: all_workers_idle (satisfied)",
	}
	assistantTurn := Message{
		ID:      "asst-1",
		Role:    MessageRoleAssistant,
		Content: "Acknowledged results and continuing.",
	}
	freshKick := Message{
		ID:           "kick-2",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   MessageVisibilityInternal,
		Content:      "fresh instruction\n\nfresh data",
		ContentParts: []MessageContentPart{
			{
				Content:   "fresh instruction",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			},
			{
				Content:   "fresh data",
				Origin:    MessageOriginHost,
				Authority: ContentAuthorityNone,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceWorkerResultData,
			},
		},
	}

	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Verify all cards"},
		waitWake,
		kickMsg,
		assistantTurn,
		freshKick,
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 5 {
		t.Fatalf("len(projected) = %d, want 5", len(projected))
	}

	// Historical resolved wait must be demoted to attributed historical data.
	projWake := projected[1]
	if projWake.Authority != ContentAuthorityNone {
		t.Fatalf("historical wake authority = %q, want none", projWake.Authority)
	}
	if len(projWake.ContentParts) != 1 || projWake.ContentParts[0].Source != ContentSourceHistoricalWaitEvent {
		t.Fatalf("historical wake parts = %+v, want single %q", projWake.ContentParts, ContentSourceHistoricalWaitEvent)
	}
	if projWake.ContentParts[0].Authority != ContentAuthorityNone || projWake.ContentParts[0].TrustTier != ContentTrustTierTrusted {
		t.Fatalf("historical wake part provenance = %+v", projWake.ContentParts[0])
	}

	// Historical kick must expire instruction part and retain worker result data.
	projKick := projected[2]
	if projKick.Authority != ContentAuthorityNone {
		t.Fatalf("historical kick authority = %q, want none", projKick.Authority)
	}
	if len(projKick.ContentParts) != 1 || projKick.ContentParts[0].Source != ContentSourceWorkerResultData {
		t.Fatalf("historical kick parts = %+v, want single %q", projKick.ContentParts, ContentSourceWorkerResultData)
	}
	if projKick.Content != "worker data body" {
		t.Fatalf("historical kick content = %q, want %q", projKick.Content, "worker data body")
	}

	// Fresh kick after the last assistant boundary keeps both instruction and data.
	projFresh := projected[4]
	if projFresh.Authority != ContentAuthoritySystem || len(projFresh.ContentParts) != 2 {
		t.Fatalf("fresh kick was unexpectedly stripped: authority=%q parts=%+v", projFresh.Authority, projFresh.ContentParts)
	}

	// Durable transcript must remain completely unmutated.
	if durable[1].Authority != ContentAuthoritySystem || len(durable[1].ContentParts) != 0 {
		t.Fatalf("durable wake was mutated: %+v", durable[1])
	}
	if durable[2].Authority != ContentAuthoritySystem || len(durable[2].ContentParts) != 2 {
		t.Fatalf("durable kick was mutated: %+v", durable[2])
	}

	// Projection must be idempotent.
	again := FilterProviderPromptHistory(projected)
	if len(again) != len(projected) || again[2].Content != projected[2].Content ||
		len(again[1].ContentParts) != 1 || again[1].ContentParts[0].Source != ContentSourceHistoricalWaitEvent {
		t.Fatalf("projection is not idempotent: %+v", again)
	}
}

func TestFilterProviderPromptHistoryDropsInstructionOnlyHistoricalKick(t *testing.T) {
	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Start"},
		{
			ID:           "kick-inst-only",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "worker.task.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "instruction only",
			ContentParts: []MessageContentPart{{
				Content:   "instruction only",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			}},
		},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Continuing"},
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 2 {
		t.Fatalf("len(projected) = %d, want 2 (instruction-only historical kick dropped)", len(projected))
	}
	if projected[0].ID != "u-1" || projected[1].ID != "asst-1" {
		t.Fatalf("unexpected surviving IDs: %q, %q", projected[0].ID, projected[1].ID)
	}
	// Durable slice stays intact.
	if len(durable) != 3 {
		t.Fatalf("durable slice mutated")
	}
}

func TestFilterProviderPromptHistoryDemotesRestoredLegacyUntaggedHostKick(t *testing.T) {
	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Check cards"},
		{
			ID:           "legacy-kick-1",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "worker.task.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "Legacy kick text with worker digest and old directive",
		},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Acknowledged."},
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 3 {
		t.Fatalf("len(projected) = %d, want 3", len(projected))
	}
	legacy := projected[1]
	if legacy.Authority != ContentAuthorityNone {
		t.Fatalf("restored legacy kick authority = %q, want none", legacy.Authority)
	}
	if len(legacy.ContentParts) != 1 || legacy.ContentParts[0].Source != ContentSourceWorkerResultData ||
		legacy.ContentParts[0].Authority != ContentAuthorityNone {
		t.Fatalf("restored legacy kick parts = %+v, want single none-authority data part", legacy.ContentParts)
	}
	// Durable transcript stays unmutated.
	if durable[1].Authority != ContentAuthoritySystem || len(durable[1].ContentParts) != 0 {
		t.Fatalf("durable legacy kick was mutated: %+v", durable[1])
	}
}

func TestFilterProviderPromptHistoryPreservesUnrelatedHostKick(t *testing.T) {
	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Run scan"},
		{
			ID:           "scan-kick-1",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "scan.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "Security scan finished with 0 regressions.",
		},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Reviewed scan."},
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 3 {
		t.Fatalf("len(projected) = %d, want 3", len(projected))
	}
	scanKick := projected[1]
	if scanKick.Authority != ContentAuthoritySystem {
		t.Fatalf("unrelated host kick authority = %q, want system", scanKick.Authority)
	}
	if len(scanKick.ContentParts) != 0 {
		t.Fatalf("unrelated host kick must not be relabeled as worker data: %+v", scanKick.ContentParts)
	}
}
