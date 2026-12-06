package api

import "testing"

func TestMidTurnNoteIDIsDeterministicPerCarrier(t *testing.T) {
	t.Parallel()
	if MidTurnNoteID("a") != MidTurnNoteID(" a ") || MidTurnNoteID("a") == MidTurnNoteID("b") {
		t.Fatal("note id must derive from the carrier alone")
	}
}

// AC-MID-11, AC-MID-17, BR08/I9: FilterPromptHistory retains derived mid-turn
// notes for loop guards, while DropDerivedMidTurnNotes removes them before
// provider assembly so the model reads published text once, on its carrier.
func TestPromptHistoryProjectsPublishedTextOnItsCarrier(t *testing.T) {
	t.Parallel()
	carrier := Message{ID: "c1", Role: MessageRoleAssistant, Content: "Checking [read#1:2].", ToolCalls: []ToolCall{{ID: "t1", Name: "read"}}}
	derived := Message{ID: MidTurnNoteID("c1"), Role: MessageRoleAssistant, Kind: MessageKindAgentNote, Content: "Checking."}
	result := Message{ID: "r1", Role: MessageRoleTool, ToolResult: &ToolResult{ToolCallID: "t1"}}
	toolNote := Message{ID: "old-note", Role: MessageRoleAssistant, Kind: MessageKindAgentNote, Content: "From surface_note."}

	// Loop/guard projection retains the derived note after the contiguous tool group.
	kept := FilterPromptHistory([]Message{carrier, derived, result, toolNote})
	if len(kept) != 4 || kept[0].ID != "c1" || kept[1].ID != "r1" || kept[2].ID != derived.ID || kept[3].ID != "old-note" {
		t.Fatalf("FilterPromptHistory = %+v", kept)
	}

	// Provider projection drops the derived note when its carrier is present.
	got := DropDerivedMidTurnNotes(kept)
	if len(got) != 3 || got[0].ID != "c1" || got[1].ID != "r1" || got[2].ID != "old-note" {
		t.Fatalf("DropDerivedMidTurnNotes = %+v", got)
	}

	// Even if a carrier's unanswered tool calls are closed, the carrier still
	// holds the text so its derived note is still dropped for the provider.
	closed := DropDerivedMidTurnNotes(FilterPromptHistory([]Message{carrier, derived}))
	if len(closed) != 1 || closed[0].ID != "c1" {
		t.Fatalf("closed carrier DropDerivedMidTurnNotes = %+v", closed)
	}

	// With its carrier compacted away, the note is the only copy left.
	if got := DropDerivedMidTurnNotes(FilterPromptHistory([]Message{derived, result})); len(got) != 2 || got[0].ID != derived.ID {
		t.Fatalf("orphaned note dropped: %+v", got)
	}
}
