package api

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"
)

func TestFilterPromptHistoryDropsBoundariesKeepsInternalUserKicks(t *testing.T) {
	in := []Message{
		{ID: "b1", Role: MessageRoleSystem, Kind: MessageKindWorkflowBoundary, Content: ""},
		{ID: "i1", Role: MessageRoleUser, Content: "kick", Visibility: MessageVisibilityInternal},
		{ID: "u1", Role: MessageRoleUser, Content: "build game", Visibility: MessageVisibilityTranscript},
		{ID: "a1", Role: MessageRoleAssistant, Content: "ok"},
	}
	out := FilterPromptHistory(in)
	if len(out) != 3 {
		t.Fatalf("len = %d want 3: %+v", len(out), out)
	}
	if out[0].ID != "i1" || out[1].ID != "u1" || out[2].ID != "a1" {
		t.Fatalf("ids = %v", []string{out[0].ID, out[1].ID, out[2].ID})
	}
}

func TestFilterPromptHistoryDropsKindsExcludedFromModelHistory(t *testing.T) {
	in := []Message{
		{ID: "u1", Role: MessageRoleUser, Content: "redesign ibm.com"},
		{ID: "warm", Role: MessageRoleSystem, Kind: MessageKindIndexWarming, Content: "Warmed web index — 5 hosts, 5 pages · Define directions"},
		{ID: "warm-meta", Role: MessageRoleSystem, Kind: MessageKindIndexWarming, IndexWarming: &IndexWarmingMeta{Trigger: "search", Pages: 2}, Content: "Warmed web index — 2 pages"},
		{ID: "pu", Role: MessageRoleSystem, Kind: MessageKindProgressUpdate},
		{ID: "pc", Role: MessageRoleSystem, Kind: MessageKindProgressComplete, ProgressComplete: &ProgressCompleteMeta{}},
		{ID: "fb", Role: MessageRoleSystem, Kind: MessageKindWorkflowFeedback, WorkflowFeedback: &WorkflowFeedbackMeta{Prompt: "pick one"}},
		{ID: "explain", Role: MessageRoleSystem, Kind: MessageKindWorkflowExplain, Content: "A full scan runs first"},
		{ID: "explain-meta", Role: MessageRoleSystem, Kind: MessageKindWorkflowExplain, WorkflowExplain: &WorkflowExplainMeta{PhaseID: "ingest"}},
		{ID: "plan", Role: MessageRoleSystem, Kind: MessageKindBlueprint, Blueprint: &BlueprintMeta{}},
		{ID: "bound", Role: MessageRoleSystem, Kind: MessageKindWorkflowBoundary, WorkflowBoundary: &WorkflowBoundaryMeta{}},
		{ID: "a1", Role: MessageRoleAssistant, Content: "here are options"},
	}
	out := FilterPromptHistory(in)
	if len(out) != 2 {
		t.Fatalf("len = %d want 2 (user+assistant): %+v", len(out), out)
	}
	if out[0].ID != "u1" || out[1].ID != "a1" {
		t.Fatalf("ids = %v want u1,a1", []string{out[0].ID, out[1].ID})
	}
}

// A row enters prompt history exactly when its kind's declared model_history
// says so, whatever payload objects it carries.
func TestPromptHistoryFollowsDeclaredKind(t *testing.T) {
	messageType := reflect.TypeFor[Message]()
	for _, kind := range append(AllMessageKindValues(), "") {
		want := !kind.ExcludedFromModelHistory()
		for _, role := range []MessageRole{MessageRoleUser, MessageRoleAssistant, MessageRoleSystem} {
			bare := Message{ID: "row", Role: role, Kind: kind, Content: "text"}
			if IsPromptHistoryMessage(bare) != want {
				t.Fatalf("%s row of kind %q in prompt history = %t, declared %t", role, kind, !want, want)
			}
			for i := range messageType.NumField() {
				field := messageType.Field(i)
				if field.Type.Kind() != reflect.Pointer || field.Type.Elem().Kind() != reflect.Struct {
					continue
				}
				withPayload := bare
				reflect.ValueOf(&withPayload).Elem().Field(i).Set(reflect.New(field.Type.Elem()))
				if IsPromptHistoryMessage(withPayload) != want {
					t.Fatalf("%s row of kind %q with %s in prompt history = %t, declared %t", role, kind, field.Name, !want, want)
				}
			}
		}
	}
}

func TestRehydrateTranscriptProjectionFields(t *testing.T) {
	canonical := Message{
		ID: "warm", Role: MessageRoleSystem, Kind: MessageKindIndexWarming,
		IndexWarming: &IndexWarmingMeta{Trigger: "declared_url", Pages: 3},
		Content:      "Warmed web index — 1 host, 3 pages · topic",
	}
	lossy := Message{ID: "warm", Role: MessageRoleSystem, Content: canonical.Content}
	got := RehydrateTranscriptProjectionFields(lossy, canonical)
	if got.Kind != MessageKindIndexWarming || !got.Kind.ExcludedFromModelHistory() {
		t.Fatalf("restored = %+v want index_warming chrome", got)
	}
	if IsPromptHistoryMessage(got) {
		t.Fatal("restored chrome must stay outside prompt history")
	}
}

func TestRehydrateTranscriptProjectionFieldsPreservesDraftLifecycle(t *testing.T) {
	canonical := Message{
		ID: "draft", Role: MessageRoleAssistant, Kind: MessageKindDraft,
		Visibility: MessageVisibilityTranscript, DraftStatus: DraftStatusCommitted,
		DraftVersionCount: 3, WorkflowRunID: "run-1", Ord: 7, Seq: 11,
	}
	got := RehydrateTranscriptProjectionFields(
		Message{ID: "draft", Role: MessageRoleAssistant, Content: "compacted"},
		canonical,
	)
	if got.Kind != MessageKindDraft || got.DraftStatus != DraftStatusCommitted ||
		got.DraftVersionCount != 3 || got.WorkflowRunID != "run-1" ||
		got.Ord != 7 || got.Seq != 11 {
		t.Fatalf("rehydrated draft = %+v", got)
	}
}

func TestEnsureToolCallGroupContiguityForPromptMovesInternalNudgeAfterTools(t *testing.T) {
	in := []Message{
		{ID: "a1", Role: MessageRoleAssistant, ToolCalls: []ToolCall{
			{ID: "call_a", Name: "grep"},
			{ID: "call_b", Name: "read"},
		}},
		{ID: "n1", Role: MessageRoleUser, Content: "[host:coordinator-citation-grounding] Rejected", Visibility: MessageVisibilityInternal},
		{ID: "t1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_a", Tool: "grep"}, Content: "grep ok"},
		{ID: "t2", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_b", Tool: "read"}, Content: "read ok"},
	}
	out := EnsureToolCallGroupContiguityForPrompt(in)
	if len(out) != 4 {
		t.Fatalf("len = %d want 4: %+v", len(out), out)
	}
	if out[0].ID != "a1" || out[1].ID != "t1" || out[2].ID != "t2" || out[3].ID != "n1" {
		t.Fatalf("order = %v want a1,t1,t2,n1", []string{out[0].ID, out[1].ID, out[2].ID, out[3].ID})
	}
}

func TestEnsureToolCallGroupContiguityForPromptMovesAgentNoteAfterSiblingTools(t *testing.T) {
	in := []Message{
		{ID: "a1", Role: MessageRoleAssistant, ToolCalls: []ToolCall{
			{ID: "call_note", Name: "surface_note"},
			{ID: "call_task", Name: "task"},
		}},
		{ID: "t-note", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_note", Tool: "surface_note"}, Content: "noted"},
		{ID: "note", Role: MessageRoleAssistant, Kind: MessageKindAgentNote, Visibility: MessageVisibilityTranscript, Content: "A verified milestone."},
		{ID: "t-task", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_task", Tool: "task"}, Content: "enqueued"},
	}
	out := EnsureToolCallGroupContiguityForPrompt(in)
	if len(out) != 4 {
		t.Fatalf("len = %d want 4: %+v", len(out), out)
	}
	if out[0].ID != "a1" || out[1].ID != "t-note" || out[2].ID != "t-task" || out[3].ID != "note" {
		t.Fatalf("order = %v want a1,t-note,t-task,note", []string{out[0].ID, out[1].ID, out[2].ID, out[3].ID})
	}
}

func TestEnsureToolCallGroupContiguityForPromptDoesNotSettleOnUnmatchedResult(t *testing.T) {
	in := []Message{
		{ID: "a1", Role: MessageRoleAssistant, ToolCalls: []ToolCall{
			{ID: "call_a", Name: "grep"},
			{ID: "call_b", Name: "read"},
		}},
		{ID: "orphan", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "other", Tool: "read"}},
		{ID: "note", Role: MessageRoleAssistant, Kind: MessageKindAgentNote, Visibility: MessageVisibilityTranscript},
		{ID: "t1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_a", Tool: "grep"}},
		{ID: "t2", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_b", Tool: "read"}},
	}
	out := EnsureToolCallGroupContiguityForPrompt(in)
	if len(out) != 5 {
		t.Fatalf("len = %d want 5: %+v", len(out), out)
	}
	if out[0].ID != "a1" || out[1].ID != "orphan" || out[2].ID != "t1" || out[3].ID != "t2" || out[4].ID != "note" {
		t.Fatalf("order = %v want a1,orphan,t1,t2,note", []string{out[0].ID, out[1].ID, out[2].ID, out[3].ID, out[4].ID})
	}
}

func TestSpanScrollAnchorPrefersUserSlash(t *testing.T) {
	boundary := Message{ID: "b1", Kind: MessageKindWorkflowBoundary, Visibility: MessageVisibilityTranscript}
	appended := []Message{
		{ID: "u1", Role: MessageRoleUser, Content: "/plan"},
		boundary,
	}
	if got := SpanScrollAnchor(appended, boundary); got != "u1" {
		t.Fatalf("anchor = %q want u1", got)
	}
}

func TestSpanScrollAnchorAmbientEmpty(t *testing.T) {
	boundary := Message{ID: "b1", Kind: MessageKindWorkflowBoundary, Visibility: MessageVisibilityInternal}
	if got := SpanScrollAnchor([]Message{boundary}, boundary); got != "" {
		t.Fatalf("anchor = %q want empty for ambient", got)
	}
}

func TestSpanScrollAnchorCatalogBoundaryFallback(t *testing.T) {
	boundary := Message{ID: "b1", Kind: MessageKindWorkflowBoundary, Visibility: MessageVisibilityTranscript}
	if got := SpanScrollAnchor([]Message{boundary}, boundary); got != "b1" {
		t.Fatalf("anchor = %q want b1", got)
	}
}

func TestFilterPromptHistoryDropsWithdrawnProposalAndItsUnansweredCalls(t *testing.T) {
	// The shape a queue Send leaves behind: the proposal is withdrawn before its tool
	// calls run, so nothing ever answers them. Replaying the row poisons every later
	// turn, because the provider rejects a tool-call group no result closes.
	in := []Message{
		{ID: "u1", Role: MessageRoleUser, Content: "count to four"},
		{
			ID: "a-withdrawn", Role: MessageRoleAssistant, Kind: MessageKindDraft,
			DraftStatus: DraftStatusWithdrawn,
			ToolCalls:   []ToolCall{{ID: "call_dead", Name: "command"}},
		},
		{ID: "u2", Role: MessageRoleUser, Kind: MessageKindUserContinuation, Content: "stop, say ALPHA"},
		{
			ID: "a-live", Role: MessageRoleAssistant, Content: "ALPHA",
			ToolCalls: []ToolCall{{ID: "call_live", Name: "command"}},
		},
		{ID: "t1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_live"}},
	}
	out := FilterPromptHistory(in)
	for _, msg := range out {
		if msg.ID == "a-withdrawn" {
			t.Fatal("withdrawn proposal reached model history")
		}
		for _, tc := range msg.ToolCalls {
			if tc.ID == "call_dead" {
				t.Fatal("unanswered tool call reached model history")
			}
		}
	}
	if len(out) != 4 {
		t.Fatalf("len = %d want 4: %+v", len(out), out)
	}
}

func TestFilterPromptHistoryKeepsWithdrawnRowOutOfHistoryButNotTheTranscript(t *testing.T) {
	withdrawn := Message{
		ID: "a1", Role: MessageRoleAssistant, Kind: MessageKindDraft,
		DraftStatus: DraftStatusWithdrawn, Content: "half a thought",
	}
	if !IsRetractedAttemptMessage(withdrawn) {
		t.Fatal("withdrawn draft must classify as a retracted attempt")
	}
	if IsPromptHistoryMessage(withdrawn) {
		t.Fatal("withdrawn draft must stay out of prompt history")
	}
	if withdrawn.Kind.ExcludedFromModelHistory() {
		t.Fatal("a retracted attempt is not transcript chrome — it stays visible as audit")
	}
}

func TestIsPromptHistoryMessageKeepsCommittedAndExcludesRejectedDrafts(t *testing.T) {
	committed := Message{
		ID: "a1", Role: MessageRoleAssistant, Kind: MessageKindDraft,
		DraftStatus: DraftStatusCommitted, Content: "step one done",
	}
	if !IsPromptHistoryMessage(committed) {
		t.Fatal("a committed draft is canonical model history")
	}
	// A rejected coordinator attempt is retracted: host guidance nudges teach the model.
	rejected := Message{
		ID: "a2", Role: MessageRoleAssistant, DraftStatus: DraftStatusRejected, Content: "refused body",
	}
	if IsPromptHistoryMessage(rejected) {
		t.Fatal("a rejected attempt is retracted and must stay out of prompt history")
	}
}

func TestFilterPromptHistoryDropsSupersededReport(t *testing.T) {
	in := []Message{
		{ID: "u1", Role: MessageRoleUser, Content: "ship it"},
		{ID: "old", Role: MessageRoleAssistant, Kind: MessageKindSuperseded, Content: "ungrounded claim"},
		{ID: "new", Role: MessageRoleAssistant, Content: "grounded claim"},
	}
	out := FilterPromptHistory(in)
	if len(out) != 2 || out[1].ID != "new" {
		t.Fatalf("out = %+v want u1,new", out)
	}
}

func TestCloseToolCallGroupsForPromptKeepsPartiallyAnsweredGroups(t *testing.T) {
	in := []Message{
		{
			ID: "a1", Role: MessageRoleAssistant, Content: "working",
			ToolCalls: []ToolCall{{ID: "answered"}, {ID: "orphan"}},
		},
		{ID: "t1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "answered"}},
	}
	out := CloseToolCallGroupsForPrompt(in)
	if len(out) != 2 {
		t.Fatalf("len = %d want 2: %+v", len(out), out)
	}
	if len(out[0].ToolCalls) != 1 || out[0].ToolCalls[0].ID != "answered" {
		t.Fatalf("tool calls = %+v want only the answered one", out[0].ToolCalls)
	}
	if out[0].Content != "working" {
		t.Fatalf("content = %q want the prose kept", out[0].Content)
	}
}

func TestCloseToolCallGroupsForPromptLeavesToolRowsAlone(t *testing.T) {
	// A standalone host event row carries no tool call id, and a guard-reject refusal
	// may outlive the assistant row that proposed it. Neither may be dropped here.
	in := []Message{
		{ID: "host", Role: MessageRoleTool, ToolResult: &ToolResult{Content: "overlay event"}},
		{ID: "refusal", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "gone"}},
	}
	out := CloseToolCallGroupsForPrompt(in)
	if len(out) != 2 {
		t.Fatalf("len = %d want 2: %+v", len(out), out)
	}
}

func TestCloseToolCallGroupsForPromptIsAStableNoOpWhenEveryCallIsAnswered(t *testing.T) {
	in := []Message{
		{ID: "a1", Role: MessageRoleAssistant, ToolCalls: []ToolCall{{ID: "c1"}, {ID: "c2"}}},
		{ID: "t1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "c1"}},
		{ID: "t2", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "c2"}},
	}
	out := CloseToolCallGroupsForPrompt(in)
	if len(out) != 3 || len(out[0].ToolCalls) != 2 {
		t.Fatalf("out = %+v want the input unchanged", out)
	}
}

func TestRehydrateReasoningRequiresUnchangedAssistant(t *testing.T) {
	canonical := Message{ID: "a", Role: MessageRoleAssistant, Content: "answer", ToolCalls: []ToolCall{{ID: "call", Name: "read"}}, ModelReasoning: &ModelReasoning{ProviderID: "p", Model: "m", Text: "trace"}}
	for _, change := range []string{"unchanged", "text", "calls", "compacted", "role", "canonical role"} {
		t.Run(change, func(t *testing.T) {
			projected := canonical
			projected.ModelReasoning = nil
			source := canonical
			switch change {
			case "text":
				projected.Content = "summary"
			case "calls":
				projected.ToolCalls = nil
			case "compacted":
				projected.CompactedChunk = &CompactedChunkMeta{Strategy: "summarize"}
			case "role":
				projected.Role = MessageRoleUser
			case "canonical role":
				source.Role = MessageRoleUser
			}
			got := RehydrateTranscriptProjectionFields(projected, source)
			if (got.ModelReasoning != nil) != (change == "unchanged") {
				t.Fatalf("%s reasoning eligibility incorrect", change)
			}
		})
	}
}

func TestPromptRecoveryPrecedesReusedDraftAndSuccessfulTools(t *testing.T) {
	for _, tool := range []bool{false, true} {
		draft := Message{ID: "draft", Role: MessageRoleAssistant, Content: "accepted", Ord: 2, DraftStatus: DraftStatusCommitted}
		history := []Message{{ID: "user", Role: MessageRoleUser, Content: "do the work", Ord: 1}, draft}
		if tool {
			history[1].ToolCalls = []ToolCall{{ID: "call", Name: "promote_overlay"}}
			history = append(history, Message{ID: "result", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call", Tool: "promote_overlay"}, Content: "merged", Ord: 3})
		}
		for _, code := range []string{"FIRST", "SECOND"} {
			history = append(history, Message{ID: code, Role: MessageRoleUser, Origin: MessageOriginHost, Authority: ContentAuthoritySystem,
				Visibility: MessageVisibilityInternal, Kind: MessageKindCoordinatorGuidance, HostSignalID: DraftRecoverySignal("draft", "guidance:"+code), Content: "retry"})
		}
		for pass := 0; pass < 2; pass++ {
			got := FilterPromptHistory(history)
			want := []string{"user", "FIRST", "SECOND", "draft"}
			if tool {
				want = append(want, "result")
			}
			if len(got) != len(want) {
				t.Fatalf("tool=%v: length=%d", tool, len(got))
			}
			for i, id := range want {
				if got[i].ID != id {
					t.Fatalf("tool=%v pass=%d position=%d got=%s want=%s", tool, pass, i, got[i].ID, id)
				}
			}
			if got[3].Ord != 2 {
				t.Fatal("prompt ordering rewrote immutable transcript position")
			}
			if pass == 0 && history[1].ID != "draft" {
				t.Fatal("projection mutated source history")
			}
			history = got
		}
	}
}

func TestPromptRecoveryRequiresHostIdentityAndPresentTarget(t *testing.T) {
	valid := Message{ID: "recovery", Role: MessageRoleUser, Origin: MessageOriginHost, Authority: ContentAuthoritySystem,
		Visibility: MessageVisibilityInternal, Kind: MessageKindCoordinatorGuidance, HostSignalID: DraftRecoverySignal("draft", "guidance:RETRY")}
	for _, change := range []func(*Message){
		func(m *Message) { m.Origin = MessageOriginUser },
		func(m *Message) { m.Authority = ContentAuthorityNone },
		func(m *Message) { m.Visibility = MessageVisibilityTranscript },
		func(m *Message) { m.Kind = "" },
		func(m *Message) { m.HostSignalID = DraftRecoverySignal("missing", "guidance:RETRY") },
		func(m *Message) { m.HostSignalID = "draft-recovery:malformed" },
	} {
		recovery := valid
		change(&recovery)
		got := FilterPromptHistory([]Message{{ID: "draft", Role: MessageRoleAssistant, Content: "done"}, recovery})
		if got[0].ID != "draft" || got[1].ID != "recovery" {
			t.Fatal("unrelated or untrusted message changed history order")
		}
	}
	if DraftRecoverySignal("", "signal") != "signal" || DraftRecoverySignal("bad:id", "signal") != "signal" {
		t.Fatal("invalid draft identity was encoded")
	}
	projected := RehydrateTranscriptProjectionFields(Message{ID: valid.ID}, valid)
	if projected.HostSignalID != valid.HostSignalID {
		t.Fatal("lossy history roundtrip lost recovery identity")
	}
}

func TestPromptRecoveryDoesNotAnchorAnonymousHistory(t *testing.T) {
	history := []Message{{Role: MessageRoleAssistant, Content: "answer"}, {Role: MessageRoleUser, Content: "next instruction"}}
	got := FilterPromptHistory(history)
	if got[0].Role != MessageRoleAssistant || got[1].Role != MessageRoleUser {
		t.Fatal("anonymous history was reordered without a recovery reference")
	}
}

func TestPromptRecoveryConservesInterleavedConversation(t *testing.T) {
	for seed := int64(0); seed < 32; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			var history, recoveries []Message
			for turn := 0; turn < 3; turn++ {
				id := fmt.Sprint(turn)
				history = append(history,
					Message{ID: "user-" + id, Role: MessageRoleUser, Content: "continue"},
					Message{ID: "draft-" + id, Role: MessageRoleAssistant, DraftStatus: DraftStatusCommitted,
						ToolCalls: []ToolCall{{ID: "call-" + id, Name: "read", Args: map[string]any{"path": id}}}},
					Message{ID: "result-" + id, Role: MessageRoleTool, Content: "body-" + id,
						ToolResult: &ToolResult{ToolCallID: "call-" + id, Tool: "read"}})
				for retry := 0; retry <= turn; retry++ {
					recoveries = append(recoveries, Message{ID: fmt.Sprintf("recovery-%d-%d", turn, retry),
						Role: MessageRoleUser, Origin: MessageOriginHost, Authority: ContentAuthoritySystem,
						Visibility: MessageVisibilityInternal, Kind: MessageKindCoordinatorGuidance,
						HostSignalID: DraftRecoverySignal("draft-"+id, fmt.Sprint(retry)), Content: "repair"})
				}
			}
			rng := rand.New(rand.NewSource(seed))
			rng.Shuffle(len(recoveries), func(i, j int) { recoveries[i], recoveries[j] = recoveries[j], recoveries[i] })
			history = append(history, recoveries...)
			original := slices.Clone(history)
			projected := FilterPromptHistory(history)
			if !reflect.DeepEqual(history, original) {
				t.Fatal("projection mutated transcript")
			}
			if !reflect.DeepEqual(FilterPromptHistory(projected), projected) {
				t.Fatal("projection is not idempotent")
			}
			positions := map[string]int{}
			rows := map[string]Message{}
			for i, row := range projected {
				if _, found := rows[row.ID]; found {
					t.Fatalf("duplicated row %s", row.ID)
				}
				rows[row.ID], positions[row.ID] = row, i
			}
			if len(projected) != len(history) {
				t.Fatal("projection lost or invented rows")
			}
			lastOrdinary := -1
			lastRecovery := map[string]int{}
			for _, row := range history {
				if !reflect.DeepEqual(rows[row.ID], row) {
					t.Fatalf("row %s was altered", row.ID)
				}
				target := DraftRecoveryTarget(row)
				pos := positions[row.ID]
				if target == "" {
					if pos <= lastOrdinary {
						t.Fatal("unrelated conversation order changed")
					}
					lastOrdinary = pos
					continue
				}
				if pos >= positions[target] {
					t.Fatalf("recovery %s follows its replacement", row.ID)
				}
				if previous, found := lastRecovery[target]; found && pos <= previous {
					t.Fatal("retry order changed within a draft")
				}
				lastRecovery[target] = pos
			}
			for turn := 0; turn < 3; turn++ {
				id := fmt.Sprint(turn)
				if positions["draft-"+id] >= positions["result-"+id] {
					t.Fatal("tool result precedes its invocation")
				}
			}
		})
	}
}

func TestFilterPromptHistoryDropsConsumedPolicyFeedbackAndKeepsTrailing(t *testing.T) {
	feedback := func(id string) Message {
		return Message{
			ID: id, Role: MessageRoleUser, Origin: MessageOriginHost, Authority: ContentAuthoritySystem,
			Visibility: MessageVisibilityInternal, Kind: MessageKindCoordinatorGuidance, HostSignalID: HostSignalPolicyFeedback,
			Content: "Code: MID_TURN_NOTE_UNGROUNDED",
		}
	}
	in := []Message{
		{ID: "u1", Role: MessageRoleUser, Content: "build game"},
		{ID: "a1", Role: MessageRoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "command"}}},
		{ID: "t1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "c1", Tool: "command"}, Content: "ok"},
		feedback("pf-consumed"),
	}
	// Before the next assistant turn runs, the trailing policy_feedback row stays in the prompt.
	beforeNextAssistant := FilterPromptHistory(in)
	if len(beforeNextAssistant) != 4 || beforeNextAssistant[3].ID != "pf-consumed" {
		t.Fatalf("before next assistant = %+v, want trailing pf-consumed retained", beforeNextAssistant)
	}
	// Once a subsequent assistant turn responds, the earlier policy_feedback row is consumed and dropped,
	// while a newly emitted trailing policy_feedback row stays active for the next step.
	in = append(in,
		Message{ID: "a2", Role: MessageRoleAssistant, ToolCalls: []ToolCall{{ID: "c2", Name: "command"}}},
		Message{ID: "t2", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "c2", Tool: "command"}, Content: "ok2"},
		feedback("pf-trailing"),
	)
	afterNextAssistant := FilterPromptHistory(in)
	want := []string{"u1", "a1", "t1", "a2", "t2", "pf-trailing"}
	if len(afterNextAssistant) != len(want) {
		t.Fatalf("len = %d want %d: %+v", len(afterNextAssistant), len(want), afterNextAssistant)
	}
	for i, id := range want {
		if afterNextAssistant[i].ID != id {
			t.Fatalf("position %d = %s want %s", i, afterNextAssistant[i].ID, id)
		}
	}

	// Post-closeout policy_feedback committed at the end of a turn is retired as soon as the
	// next user intent opens, including when projected to system role in a compaction view.
	projectedCloseoutFeedback := feedback("pf-closeout")
	projectedCloseoutFeedback.Role = MessageRoleSystem
	nextTurn := append([]Message{}, afterNextAssistant[:len(afterNextAssistant)-1]...)
	nextTurn = append(nextTurn,
		projectedCloseoutFeedback,
		Message{ID: "u2", Role: MessageRoleUser, Origin: MessageOriginUser, Content: "now play a demo game"},
	)
	afterNewUserTurn := FilterPromptHistory(nextTurn)
	wantNextTurn := []string{"u1", "a1", "t1", "a2", "t2", "u2"}
	if len(afterNewUserTurn) != len(wantNextTurn) {
		t.Fatalf("after new user turn len = %d want %d: %+v", len(afterNewUserTurn), len(wantNextTurn), afterNewUserTurn)
	}
	for i, id := range wantNextTurn {
		if afterNewUserTurn[i].ID != id {
			t.Fatalf("next turn position %d = %s want %s", i, afterNewUserTurn[i].ID, id)
		}
	}

	// A next_turn advisory survives the opening user intent and mid-turn tool steps of
	// the next turn, then retires once that turn commits a final assistant reply.
	postTurnNudge := feedback("pf-post-turn")
	postTurnNudge.ContentParts = []MessageContentPart{{
		Source:  ContentSourcePolicyFeedback,
		Content: `{"retain":"next_turn"}`,
	}}
	withPostTurn := []Message{
		{ID: "u1", Role: MessageRoleUser, Origin: MessageOriginUser, Content: "show file"},
		{ID: "a1", Role: MessageRoleAssistant, Content: "done"},
		postTurnNudge,
		{ID: "u2", Role: MessageRoleUser, Origin: MessageOriginUser, Content: "next question"},
	}
	forTurn2 := FilterPromptHistory(withPostTurn)
	wantTurn2 := []string{"u1", "a1", "pf-post-turn", "u2"}
	if len(forTurn2) != len(wantTurn2) {
		t.Fatalf("turn 2 len = %d want %d: %+v", len(forTurn2), len(wantTurn2), forTurn2)
	}
	for i, id := range wantTurn2 {
		if forTurn2[i].ID != id {
			t.Fatalf("turn 2 position %d = %s want %s", i, forTurn2[i].ID, id)
		}
	}
	withTurn2Tool := append([]Message{}, withPostTurn...)
	withTurn2Tool = append(withTurn2Tool,
		Message{ID: "a2-tool", Role: MessageRoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Name: "command"}}},
		Message{ID: "t2", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "call_1", Tool: "command"}, Content: "ok"},
	)
	forTurn2FinalCall := FilterPromptHistory(withTurn2Tool)
	wantTurn2FinalCall := []string{"u1", "a1", "pf-post-turn", "u2", "a2-tool", "t2"}
	if len(forTurn2FinalCall) != len(wantTurn2FinalCall) {
		t.Fatalf("turn 2 post-tool len = %d want %d: %+v", len(forTurn2FinalCall), len(wantTurn2FinalCall), forTurn2FinalCall)
	}
	for i, id := range wantTurn2FinalCall {
		if forTurn2FinalCall[i].ID != id {
			t.Fatalf("turn 2 post-tool position %d = %s want %s", i, forTurn2FinalCall[i].ID, id)
		}
	}
	forTurn3 := FilterPromptHistory(append(withTurn2Tool,
		Message{ID: "a2", Role: MessageRoleAssistant, Content: "answered"},
		Message{ID: "u3", Role: MessageRoleUser, Origin: MessageOriginUser, Content: "follow-up"},
	))
	wantTurn3 := []string{"u1", "a1", "u2", "a2-tool", "t2", "a2", "u3"}
	if len(forTurn3) != len(wantTurn3) {
		t.Fatalf("turn 3 len = %d want %d: %+v", len(forTurn3), len(wantTurn3), forTurn3)
	}
	for i, id := range wantTurn3 {
		if forTurn3[i].ID != id {
			t.Fatalf("turn 3 position %d = %s want %s", i, forTurn3[i].ID, id)
		}
	}
}
