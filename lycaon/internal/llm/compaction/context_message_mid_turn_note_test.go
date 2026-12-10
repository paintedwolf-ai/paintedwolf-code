package compaction

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContextMessagesFromAPIPreservesRowIdentityWithDerivedNotes(t *testing.T) {
	t.Parallel()

	carrier := api.Message{
		ID:        "c-answered",
		Ord:       2,
		Role:      api.MessageRoleAssistant,
		Content:   "Checking the build output now.",
		ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "read"}},
	}
	derived := api.Message{
		ID:      api.MidTurnNoteID(carrier.ID),
		Ord:     3,
		Role:    api.MessageRoleAssistant,
		Kind:    api.MessageKindAgentNote,
		Content: "Checking the build output now.",
	}
	orphan := api.Message{
		ID:      api.MidTurnNoteID("c-compacted-away"),
		Ord:     4,
		Role:    api.MessageRoleAssistant,
		Kind:    api.MessageKindAgentNote,
		Content: "Earlier update whose carrier was compacted away.",
	}

	in := []api.Message{
		{ID: "u-1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"},
		carrier,
		derived,
		orphan,
	}
	got := ContextMessagesFromAPI(in)
	if len(got) != len(in) {
		t.Fatalf("ContextMessagesFromAPI must preserve 1:1 row identity: got %d rows, want %d", len(got), len(in))
	}
	for i := range in {
		if got[i].ID != in[i].ID || got[i].Ord != in[i].Ord {
			t.Fatalf("row[%d] = (%q, %d), want (%q, %d)", i, got[i].ID, got[i].Ord, in[i].ID, in[i].Ord)
		}
	}
}

func TestEnrichContinuationDropsCarrierMatchedDerivedNotesKeepsOrphans(t *testing.T) {
	const (
		carrierText = "UNIQUE_CARRIER_TEXT_ONCE"
		orphanText  = "UNIQUE_ORPHAN_NOTE_TEXT"
	)
	var seenInputs []string
	c := savingsCompactor(t, continuationTestSummarizer(func(_ context.Context, _, input string, _ int) (string, error) {
		seenInputs = append(seenInputs, input)
		return llmtest.SummaryJSON("Synthesized continuation fact.")
	}))
	c.cfg.SummaryInputTokens = 4000
	c.cfg.SummaryMessageTokens = 2000

	rows := []api.Message{
		{ID: "u-1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"},
		{ID: api.MidTurnNoteID("c-compacted"), Ord: 2, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: orphanText},
		{ID: "c-live", Ord: 3, Role: api.MessageRoleAssistant, Content: carrierText, ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "read"}}},
		{ID: api.MidTurnNoteID("c-live"), Ord: 4, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: carrierText},
		{ID: "r-1", Ord: 5, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "tc-1"}},
	}
	baseline := &messageview.Continuation{ThroughOrd: 5}
	_, err := c.EnrichContinuation(t.Context(), SessionInfo{}, rows, baseline, nil)
	testutil.FailErr(t, "EnrichContinuation", err)

	if len(seenInputs) == 0 {
		t.Fatal("expected summarizer to be called")
	}
	joined := strings.Join(seenInputs, "\n")
	if got := strings.Count(joined, carrierText); got != 1 {
		t.Fatalf("carrier text appeared %d times in EnrichContinuation input, want 1:\n%s", got, joined)
	}
	if got := strings.Count(joined, orphanText); got != 1 {
		t.Fatalf("orphaned note text appeared %d times in EnrichContinuation input, want 1:\n%s", got, joined)
	}
}

func TestContextMessageRoundTripRestoresEveryField(t *testing.T) {
	t.Parallel()
	var msg api.Message
	testutil.FillFields(&msg, "row")
	got := ContextMessagesToAPI(ContextMessagesFromAPI([]api.Message{msg}), []api.Message{msg})[0]
	want := msg
	want.ModelReasoning = nil // replay state returns only for an unchanged assistant turn
	gotValue, wantValue := reflect.ValueOf(got), reflect.ValueOf(want)
	for i := range gotValue.NumField() {
		if !reflect.DeepEqual(gotValue.Field(i).Interface(), wantValue.Field(i).Interface()) {
			t.Errorf("%s was lost in the round trip", gotValue.Type().Field(i).Name)
		}
	}
}
