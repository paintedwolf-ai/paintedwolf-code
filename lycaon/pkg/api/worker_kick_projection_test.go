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

func TestFilterProviderPromptHistoryPreservesFirstUseKickBeforeTriggeringUserIntentAndExpiresAfterUse(t *testing.T) {
	makeInstKick := func(id, text string) Message {
		return Message{
			ID:           id,
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "coordinator-process-finished",
			Visibility:   MessageVisibilityInternal,
			Content:      text,
			ContentParts: []MessageContentPart{{
				Content:   text,
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			}},
		}
	}
	priorKick := makeInstKick("kick-prior", "prior compose kick")
	freshKick := makeInstKick("kick-fresh", "fresh process kick handle=bg-9")
	wakeMsg := Message{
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

	// 1. Human Prompt() delivers freshKick immediately before user intent: live on first use.
	firstHumanStart := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
	}
	gotFirst := FilterProviderPromptHistory(firstHumanStart)
	if len(gotFirst) != 2 || gotFirst[0].ID != "kick-fresh" || gotFirst[0].Authority != ContentAuthoritySystem {
		t.Fatalf("human start dropped or demoted fresh kick: %+v", gotFirst)
	}

	// 2. Prior consumed kick before assistant expires, while fresh kick before triggering user intent stays live,
	//    and historical wait wake before the user intent is still demoted to attributed historical data.
	mixedHumanStart := []Message{
		priorKick,
		{ID: "u-0", Role: MessageRoleUser, Content: "earlier prompt"},
		{ID: "asst-0", Role: MessageRoleAssistant, Content: "Handled prior kick."},
		wakeMsg,
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "next prompt"},
	}
	gotMixed := FilterProviderPromptHistory(mixedHumanStart)
	if len(gotMixed) != 5 {
		t.Fatalf("len(gotMixed) = %d, want 5 (prior instruction-only kick dropped, fresh kick retained): %+v", len(gotMixed), gotMixed)
	}
	if gotMixed[0].ID != "u-0" || gotMixed[2].ID != "wake-1" || gotMixed[3].ID != "kick-fresh" || gotMixed[4].ID != "u-1" {
		t.Fatalf("unexpected mixed IDs: %+v", gotMixed)
	}
	if gotMixed[2].Authority != ContentAuthorityNone || len(gotMixed[2].ContentParts) != 1 || gotMixed[2].ContentParts[0].Source != ContentSourceHistoricalWaitEvent {
		t.Fatalf("historical wake before user intent was not demoted: %+v", gotMixed[2])
	}
	if gotMixed[3].Authority != ContentAuthoritySystem || len(gotMixed[3].ContentParts) != 1 || gotMixed[3].ContentParts[0].Source != ContentSourceKickInstruction {
		t.Fatalf("fresh kick before triggering user intent lost live instruction: %+v", gotMixed[3])
	}

	// 3. Once the assistant responds and a later unrelated user turn arrives, freshKick expires.
	afterUse := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Handled bg-9."},
		{ID: "u-2", Role: MessageRoleUser, Content: "unrelated follow-up"},
	}
	gotAfterUse := FilterProviderPromptHistory(afterUse)
	if len(gotAfterUse) != 3 || gotAfterUse[0].ID != "u-1" {
		t.Fatalf("consumed kick was not expired on later unrelated user turn: %+v", gotAfterUse)
	}

	// 4. Two consecutive user intents without an assistant reply expire kicks preceding the earlier user intent,
	//    even when followed by trailing non-decision host guidance.
	twoUserTurns := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "first"},
		{ID: "u-2", Role: MessageRoleUser, Content: "second"},
		{
			ID:           "guidance-after-u2",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindCoordinatorGuidance,
			HostSignalID: "host.guidance",
			Visibility:   MessageVisibilityInternal,
			Content:      "guidance note",
		},
	}
	gotTwoUser := FilterProviderPromptHistory(twoUserTurns)
	if len(gotTwoUser) != 3 || gotTwoUser[0].ID != "u-1" || gotTwoUser[1].ID != "u-2" || gotTwoUser[2].ID != "guidance-after-u2" {
		t.Fatalf("kick before earlier user intent stayed live across a second user turn: %+v", gotTwoUser)
	}

	// 5. Trailing non-decision host guidance after the triggering user intent must not expire the fresh kick.
	trailingGuidance := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
		{
			ID:           "guidance-1",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindCoordinatorGuidance,
			HostSignalID: "host.guidance",
			Visibility:   MessageVisibilityInternal,
			Content:      "host guidance",
		},
	}
	gotTrailingGuidance := FilterProviderPromptHistory(trailingGuidance)
	if len(gotTrailingGuidance) != 3 || gotTrailingGuidance[0].ID != "kick-fresh" || gotTrailingGuidance[0].Authority != ContentAuthoritySystem {
		t.Fatalf("trailing host guidance expired fresh kick before first assistant decision: %+v", gotTrailingGuidance)
	}

	// 6. Another fresh kick arriving after the triggering user intent before the first assistant decision
	//    must preserve both kicks live.
	secondFreshKick := makeInstKick("kick-fresh-2", "second fresh process kick handle=bg-10")
	trailingFreshKick := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
		secondFreshKick,
	}
	gotTrailingKick := FilterProviderPromptHistory(trailingFreshKick)
	if len(gotTrailingKick) != 3 ||
		gotTrailingKick[0].ID != "kick-fresh" || gotTrailingKick[0].Authority != ContentAuthoritySystem ||
		gotTrailingKick[2].ID != "kick-fresh-2" || gotTrailingKick[2].Authority != ContentAuthoritySystem {
		t.Fatalf("trailing fresh kick expired first fresh kick before assistant decision: %+v", gotTrailingKick)
	}
}
