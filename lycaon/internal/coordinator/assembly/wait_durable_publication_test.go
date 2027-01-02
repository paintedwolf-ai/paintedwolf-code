package assembly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

func closedUnansweredCarrierFixture() []api.Message {
	return []api.Message{
		{ID: "u-closed", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "inspect"},
		{
			ID:        "a-closed",
			Role:      api.MessageRoleAssistant,
			Content:   "Checking the build output now.",
			ToolCalls: []api.ToolCall{{ID: "tc-unanswered", Name: "read"}},
		},
		{
			ID:      api.MidTurnNoteID("a-closed"),
			Role:    api.MessageRoleAssistant,
			Kind:    api.MessageKindAgentNote,
			Content: "Checking the build output now.",
		},
	}
}

func compactedAwayCarrierFixture() []api.Message {
	return []api.Message{
		{ID: "u-compacted", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "continue"},
		{
			ID:      api.MidTurnNoteID("a-compacted"),
			Role:    api.MessageRoleAssistant,
			Kind:    api.MessageKindAgentNote,
			Content: "Earlier update whose carrier was compacted away.",
		},
		{
			ID:        "a-live",
			Role:      api.MessageRoleAssistant,
			Content:   "Running the next step.",
			ToolCalls: []api.ToolCall{{ID: "tc-live", Name: "command"}},
		},
		{
			ID:      api.MidTurnNoteID("a-live"),
			Role:    api.MessageRoleAssistant,
			Kind:    api.MessageKindAgentNote,
			Content: "Running the next step.",
		},
		{
			ID:         "tr-live",
			Role:       api.MessageRoleTool,
			Content:    "ok",
			ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "tc-live"},
		},
	}
}

type passthroughScanGuidance struct {
	seen []api.Message
}

func (p *passthroughScanGuidance) PrependGuidance(_ context.Context, _ string, messages []api.Message) []api.Message {
	p.seen = append([]api.Message(nil), messages...)
	return append([]api.Message{{Role: api.MessageRoleSystem, Content: "scan guidance"}}, messages...)
}

// TestBuildCompletionMessagesNilPromptsWithScanGuidanceDropsDerivedNote covers
// the Prompts==nil / ScanGuidance!=nil branch in BuildCompletionMessages so
// loop history containing durable mid-turn notes never leaks derived notes
// into PrependGuidance or provider output.
func TestBuildCompletionMessagesNilPromptsWithScanGuidanceDropsDerivedNote(t *testing.T) {
	scan := &passthroughScanGuidance{}
	engine := &AssemblyEngine{}
	engine.SetDeps(AssemblyDeps{ScanGuidance: scan})
	sess := &api.Session{
		ID:            "br08-nil-prompts",
		Posture:       api.SessionPostureBuild,
		AgentType:     orchestration.ProfileCoordinator,
		WorkspacePath: "/workspace/br08-nil-prompts",
	}
	history := sessionRows27To36Fixture()

	got, err := engine.BuildCompletionMessages(t.Context(), sess, history, nil)
	testutil.FailErr(t, "BuildCompletionMessages (Prompts==nil)", err)

	derivedNoteID := api.MidTurnNoteID("a32")
	for _, msg := range scan.seen {
		if msg.ID == derivedNoteID {
			t.Fatalf("ScanGuidance.PrependGuidance received derived note %s", derivedNoteID)
		}
	}
	for _, msg := range got {
		if msg.ID == derivedNoteID {
			t.Fatalf("BuildCompletionMessages (Prompts==nil) leaked derived note %s", derivedNoteID)
		}
	}
	if len(got) == 0 || !strings.Contains(got[0].Content, "scan guidance") {
		t.Fatalf("expected scan guidance in system message, got %+v", got)
	}
}

// TestProviderMessagesFixtureCapture exercises BuildKnownPrefix and
// BuildCompletionMessages on:
//   - session rows 27-36
//   - a carrier whose unanswered tool calls are removed by CloseToolCallGroupsForPrompt
//   - a compacted-away carrier whose orphaned note must survive
//
// When BR08_CAPTURE_PATH is set, it writes deterministic JSON for before/after
// byte-identity verification against the base commit.
func TestProviderMessagesFixtureCapture(t *testing.T) {
	type fixtureCapture struct {
		KnownPrefix        []api.Message `json:"known_prefix"`
		CompletionMessages []api.Message `json:"completion_messages"`
	}
	fixtures := []struct {
		name            string
		history         []api.Message
		mustDropNoteIDs []string
		mustKeepNoteIDs []string
	}{
		{
			name:            "session_rows_27_to_36",
			history:         sessionRows27To36Fixture(),
			mustDropNoteIDs: []string{api.MidTurnNoteID("a32")},
		},
		{
			name:            "closed_unanswered_carrier",
			history:         closedUnansweredCarrierFixture(),
			mustDropNoteIDs: []string{api.MidTurnNoteID("a-closed")},
		},
		{
			name:            "compacted_away_carrier",
			history:         compactedAwayCarrierFixture(),
			mustDropNoteIDs: []string{api.MidTurnNoteID("a-live")},
			mustKeepNoteIDs: []string{api.MidTurnNoteID("a-compacted")},
		},
	}

	captures := make(map[string]fixtureCapture, len(fixtures))
	for _, fx := range fixtures {
		engine := prefixStabilityEngine(t)
		sess := &api.Session{
			ID:            "br08-" + fx.name,
			Posture:       api.SessionPostureBuild,
			AgentType:     orchestration.ProfileCoordinator,
			WorkspacePath: "/workspace/br08-fixture",
		}
		frame, err := engine.deps().CoordinatorFrame.BuildCoordinatorTurnFrame(t.Context(), sess.ID, sess)
		testutil.FailErr(t, "build frame "+fx.name, err)

		known, err := engine.BuildKnownPrefix(t.Context(), sess, fx.history, frame)
		testutil.FailErr(t, "BuildKnownPrefix "+fx.name, err)

		engine.BeginPromptTurn(sess.ID)
		engine.SetTurnSurfaceID(sess.ID, surface.ResolveTurnProfile(frame.RunContext, sess, fx.history).SurfaceID)
		full, err := engine.BuildCompletionMessages(t.Context(), sess, fx.history, &frame)
		testutil.FailErr(t, "BuildCompletionMessages "+fx.name, err)

		if len(known) == 0 || len(full) < len(known) || !reflect.DeepEqual(known, full[:len(known)]) {
			t.Fatalf("%s: known prefix does not match completion prefix: known=%d full=%d", fx.name, len(known), len(full))
		}
		for _, id := range fx.mustDropNoteIDs {
			for _, msg := range full {
				if msg.ID == id {
					t.Fatalf("%s: derived mid-turn note %s leaked into provider messages", fx.name, id)
				}
			}
		}
		for _, id := range fx.mustKeepNoteIDs {
			found := false
			for _, msg := range full {
				if msg.ID == id {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: orphaned note %s was dropped from provider messages", fx.name, id)
			}
		}
		captures[fx.name] = fixtureCapture{
			KnownPrefix:        known,
			CompletionMessages: full,
		}
	}

	if path := os.Getenv("BR08_CAPTURE_PATH"); path != "" {
		raw, err := json.MarshalIndent(captures, "", "  ")
		testutil.FailErr(t, "marshal provider capture", err)
		testutil.FailErr(t, "write provider capture", writeExclusiveCaptureFile(path, append(raw, '\n')))
	}
}

func writeExclusiveCaptureFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func TestWriteExclusiveCaptureFileRefusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.json")
	testutil.FailErr(t, "seed existing capture file", os.WriteFile(existing, []byte("keep-me"), 0o600))

	err := writeExclusiveCaptureFile(existing, []byte("overwritten"))
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("writeExclusiveCaptureFile(existing) err = %v, want os.ErrExist", err)
	}
	got, readErr := os.ReadFile(existing)
	testutil.FailErr(t, "read existing capture file", readErr)
	if string(got) != "keep-me" {
		t.Fatalf("existing file modified: got %q, want %q", string(got), "keep-me")
	}

	fresh := filepath.Join(dir, "fresh.json")
	testutil.FailErr(t, "write fresh capture file", writeExclusiveCaptureFile(fresh, []byte("created\n")))
	gotFresh, readErr := os.ReadFile(fresh)
	testutil.FailErr(t, "read fresh capture file", readErr)
	if string(gotFresh) != "created\n" {
		t.Fatalf("fresh file contents = %q, want %q", string(gotFresh), "created\n")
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
