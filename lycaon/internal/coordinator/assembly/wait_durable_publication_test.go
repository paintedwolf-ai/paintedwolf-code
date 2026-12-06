package assembly

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func sessionRows27To36Fixture() []api.Message {
	call := func(id, name string) []api.ToolCall { return []api.ToolCall{{ID: id, Name: name}} }
	return []api.Message{
		{ID: "u", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "build it"},
		{ID: "a27", Role: api.MessageRoleAssistant, Content: "The research worker finished. I'll download the books.", ToolCalls: call("c-cmd", "command")},
		{ID: "t28", Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "c-cmd"}},
		{ID: "a32", Role: api.MessageRoleAssistant, Content: "The coordinator can't create Books/ [command#1], so I'll delegate.", ToolCalls: call("c-task", "task")},
		{ID: api.MidTurnNoteID("a32"), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "The coordinator can't create Books/ command#1, so I'll delegate."},
		{ID: "t34", Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "task", ToolCallID: "c-task"}},
		{ID: "a35", Role: api.MessageRoleAssistant, ToolCalls: call("c-wait", "wait")},
	}
}

// TestProviderMessagesFixtureCapture exercises BuildKnownPrefix and
// BuildCompletionMessages on the session rows 27-36 fixture. When
// BR08_CAPTURE_PATH is set, it writes deterministic JSON for before/after
// byte-identity verification.
func TestProviderMessagesFixtureCapture(t *testing.T) {
	engine := prefixStabilityEngine(t)
	sess := &api.Session{
		ID:            "br08-fixture",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: "/workspace/br08-fixture",
	}
	history := sessionRows27To36Fixture()
	frame, err := engine.deps().CoordinatorFrame.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
	testutil.FailErr(t, "build frame", err)

	known, err := engine.BuildKnownPrefix(t.Context(), sess, history, frame)
	testutil.FailErr(t, "BuildKnownPrefix", err)

	engine.BeginPromptTurn(sess.ID)
	engine.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frame.RunContext, sess, history).SurfaceID)
	full, err := engine.BuildCompletionMessages(t.Context(), sess, history, &frame)
	testutil.FailErr(t, "BuildCompletionMessages", err)

	if len(known) == 0 || len(full) < len(known) || !reflect.DeepEqual(known, full[:len(known)]) {
		t.Fatalf("known prefix does not match completion prefix: known=%d full=%d", len(known), len(full))
	}

	derivedNoteID := api.MidTurnNoteID("a32")
	for _, msg := range full {
		if msg.ID == derivedNoteID {
			t.Fatalf("derived mid-turn note %s leaked into provider messages", derivedNoteID)
		}
	}

	if path := os.Getenv("BR08_CAPTURE_PATH"); path != "" {
		payload := struct {
			KnownPrefix        []api.Message `json:"known_prefix"`
			CompletionMessages []api.Message `json:"completion_messages"`
		}{
			KnownPrefix:        known,
			CompletionMessages: full,
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		testutil.FailErr(t, "marshal provider capture", err)
		testutil.FailErr(t, "write provider capture", os.WriteFile(path, append(raw, '\n'), 0o600))
	}
}

// TestProviderMessagesDropDerivedNotesAcrossGeneratedWindows verifies that
// BuildKnownPrefix and BuildCompletionMessages produce identical provider
// messages whether given raw stored rows or FilterPromptHistory output, never
// leak derived mid-turn notes whose carrier is present, and retain orphaned
// notes whose carrier was compacted away.
func TestProviderMessagesDropDerivedNotesAcrossGeneratedWindows(t *testing.T) {
	rng := rand.New(rand.NewPCG(8, 20261206))
	for trial := range 40 {
		history := generateAssemblyIntentWindow(rng, trial)
		engineRaw := prefixStabilityEngine(t)
		engineFiltered := prefixStabilityEngine(t)
		sess := &api.Session{
			ID:            fmt.Sprintf("br08-prop-%d", trial),
			Posture:       api.SessionPostureBuild,
			AgentType:     orchestration.ProfileCoordinator,
			WorkspacePath: "/workspace/br08-prop",
		}
		frameRaw, err := engineRaw.deps().CoordinatorFrame.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
		testutil.FailErr(t, "frame raw", err)
		frameFiltered, err := engineFiltered.deps().CoordinatorFrame.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
		testutil.FailErr(t, "frame filtered", err)

		filtered := api.FilterPromptHistory(history)

		knownRaw, err := engineRaw.BuildKnownPrefix(t.Context(), sess, history, frameRaw)
		testutil.FailErr(t, "known raw", err)
		knownFiltered, err := engineFiltered.BuildKnownPrefix(t.Context(), sess, filtered, frameFiltered)
		testutil.FailErr(t, "known filtered", err)
		if !reflect.DeepEqual(knownRaw, knownFiltered) {
			t.Fatalf("trial %d: BuildKnownPrefix differs between stored and filtered history", trial)
		}

		engineRaw.BeginPromptTurn(sess.ID)
		engineRaw.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frameRaw.RunContext, sess, history).SurfaceID)
		fullRaw, err := engineRaw.BuildCompletionMessages(t.Context(), sess, history, &frameRaw)
		testutil.FailErr(t, "full raw", err)

		engineFiltered.BeginPromptTurn(sess.ID)
		engineFiltered.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frameFiltered.RunContext, sess, filtered).SurfaceID)
		fullFiltered, err := engineFiltered.BuildCompletionMessages(t.Context(), sess, filtered, &frameFiltered)
		testutil.FailErr(t, "full filtered", err)

		rawBytes, err := json.Marshal(fullRaw)
		testutil.FailErr(t, "marshal fullRaw", err)
		filteredBytes, err := json.Marshal(fullFiltered)
		testutil.FailErr(t, "marshal fullFiltered", err)
		if string(rawBytes) != string(filteredBytes) {
			t.Fatalf("trial %d: BuildCompletionMessages differs between stored and filtered history", trial)
		}

		presentCarriers := map[string]struct{}{}
		for _, msg := range fullRaw {
			if msg.Role == api.MessageRoleAssistant && !api.IsAgentNoteMessage(msg) && msg.ID != "" {
				presentCarriers[api.MidTurnNoteID(msg.ID)] = struct{}{}
			}
		}
		for _, msg := range fullRaw {
			if _, ok := presentCarriers[msg.ID]; ok && api.IsAgentNoteMessage(msg) {
				t.Fatalf("trial %d: derived note %s leaked when carrier is present", trial, msg.ID)
			}
		}
	}
}

func generateAssemblyIntentWindow(rng *rand.Rand, trial int) []api.Message {
	msgs := []api.Message{
		{ID: fmt.Sprintf("u-%d", trial), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "do the work"},
	}
	// Optionally include an orphaned note whose carrier was compacted away.
	if rng.IntN(2) == 0 {
		msgs = append(msgs, api.Message{
			ID:      api.MidTurnNoteID(fmt.Sprintf("compacted-%d", trial)),
			Role:    api.MessageRoleAssistant,
			Kind:    api.MessageKindAgentNote,
			Content: "Earlier update from compacted carrier.",
		})
	}
	steps := 1 + rng.IntN(5)
	for step := range steps {
		cid := fmt.Sprintf("c-%d-%d", trial, step)
		tcid := fmt.Sprintf("tc-%d-%d", trial, step)
		tool := []string{"command", "task", "read", "wait"}[rng.IntN(4)]
		hasText := rng.IntN(3) != 0
		content := ""
		if hasText {
			content = fmt.Sprintf("Working on step %d.", step)
		}
		msgs = append(msgs, api.Message{
			ID:        cid,
			Role:      api.MessageRoleAssistant,
			Content:   content,
			ToolCalls: []api.ToolCall{{ID: tcid, Name: tool}},
		})
		if hasText && rng.IntN(2) == 0 {
			msgs = append(msgs, api.Message{
				ID:      api.MidTurnNoteID(cid),
				Role:    api.MessageRoleAssistant,
				Kind:    api.MessageKindAgentNote,
				Content: content,
			})
		}
		answered := step < steps-1 || rng.IntN(2) == 0
		if answered {
			msgs = append(msgs, api.Message{
				ID:         fmt.Sprintf("tr-%d-%d", trial, step),
				Role:       api.MessageRoleTool,
				Content:    "ok",
				ToolResult: &api.ToolResult{Tool: tool, ToolCallID: tcid},
			})
		}
		if rng.IntN(4) == 0 {
			msgs = append(msgs, api.Message{
				ID:      fmt.Sprintf("tool-note-%d-%d", trial, step),
				Role:    api.MessageRoleAssistant,
				Kind:    api.MessageKindAgentNote,
				Content: "Standalone note.",
			})
		}
	}
	return msgs
}
