package promptloop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

type visualFixture struct {
	loop    *PromptLoop
	store   visual.Store
	session *api.Session
	covers  []string
}

func newVisualFixture(t *testing.T, maxBytes int, coverErr error) *visualFixture {
	t.Helper()
	f := &visualFixture{store: visual.NewMemoryStore(), session: &api.Session{ID: "root-1", ProjectID: "proj-1"}}
	f.loop, _ = newFramingBoundaryPromptLoop(t, maxBytes)
	f.loop.Tools.Context.Deps.RootSessionID = func(context.Context, string) string { return f.session.ID }
	f.loop.Tools.Deps.VisualStore = f.store
	f.loop.Tools.Deps.DesignateProjectCover = func(_ context.Context, projectID, rootSessionID, artifactID string) error {
		f.covers = append(f.covers, projectID+"/"+rootSessionID+"/"+artifactID)
		return coverErr
	}
	return f
}

// requirePicture returns the ID of the one stored picture, which the result
// and the text the model reads must name.
func (f *visualFixture) requirePicture(t *testing.T, msg api.Message) string {
	t.Helper()
	stored, err := f.store.ListTree(t.Context(), f.session.ID)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored pictures=%d err=%v", len(stored), err)
	}
	result := msg.ToolResult
	if result == nil || result.Visual == nil || result.Visual.ID != stored[0].ID || !result.Visual.Perceive {
		t.Fatalf("result does not carry the picture %s: %+v", stored[0].ID, result)
	}
	if msg.Content != result.Content || !strings.Contains(msg.Content, result.Visual.ID) {
		t.Fatalf("text does not name the picture %s: %q", result.Visual.ID, msg.Content)
	}
	return result.Visual.ID
}

func pngCapture() *tools.VisualCapture {
	return &tools.VisualCapture{
		Bytes: visual.TestPNG1x1Bytes(), Mime: "image/png", Source: api.VisualArtifactSourceCapture,
		Caption: "board", Perceive: true, Projected: true,
	}
}

func TestAcceptedCaptureStoresItsPictureAndDesignatesTheCover(t *testing.T) {
	for name, tc := range map[string]struct {
		tool     string
		coverErr error
		cover    bool
	}{
		"capture":             {tool: "capture_page", cover: true},
		"cover not recorded":  {tool: "capture_page", cover: true, coverErr: errors.New("cover bind failed")},
		"annotated measuring": {tool: "measure_page"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newVisualFixture(t, 4096, tc.coverErr)
			call := api.ToolCall{ID: "call-1", Name: tc.tool}
			run := toolInvocation{content: `{"mime":"image/png"}`, captures: toolCaptures{visual: pngCapture()}}
			if _, refused := f.loop.Batch.fitToolOutputToProjectedWire(t.Context(), f.session, f.session.ID, call, "assistant", api.MessageOriginTool, tools.ToolContext{}, &run); refused {
				t.Fatal("small result was refused")
			}
			if stored, err := f.store.ListTree(t.Context(), f.session.ID); err != nil || len(stored) != 0 || len(f.covers) != 0 {
				t.Fatalf("measuring published %d pictures and %d covers, err=%v", len(stored), len(f.covers), err)
			}

			msg := f.loop.Tools.composeToolResultMessage(t.Context(), f.session, f.session.ID, call, "assistant", api.MessageOriginTool, &run)

			id := f.requirePicture(t, msg)
			if !strings.HasPrefix(msg.Content, `{"artifact_id":"`+id+`"`) {
				t.Fatalf("artifact_id must lead JSON for compaction survival: %s", msg.Content)
			}
			if msg.ToolResult.Outcome != api.ToolResultOutcomeCompleted {
				t.Fatalf("outcome = %q", msg.ToolResult.Outcome)
			}
			covered := len(f.covers) == 1 && f.covers[0] == "proj-1/root-1/"+id
			if covered != tc.cover || len(f.covers) > 1 {
				t.Fatalf("covers = %v", f.covers)
			}
		})
	}
}

// A refused call keeps the picture it took, whichever step refused it, and
// never becomes the project's cover.
func TestRejectedCallKeepsItsPicture(t *testing.T) {
	call := api.ToolCall{ID: "call-1", Name: "capture_page"}
	for name, settle := range map[string]func(*visualFixture, toolInvocation) singleToolOutcome{
		"by the tool": func(f *visualFixture, run toolInvocation) singleToolOutcome {
			run = run.refusedBy(guidance.NewRefusal(policycode.CaptureActionFailed, "The step failed."))
			return f.loop.Batch.settleRejectedToolCall(t.Context(), f.session, f.session.ID, call, "assistant", run)
		},
		"by its size": func(f *visualFixture, run toolInvocation) singleToolOutcome {
			out, refused := f.loop.Batch.fitToolOutputToProjectedWire(t.Context(), f.session, f.session.ID, call, "assistant", api.MessageOriginTool, tools.ToolContext{}, &run)
			if !refused {
				t.Fatal("oversized result was accepted")
			}
			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newVisualFixture(t, 16, nil)
			out := settle(f, toolInvocation{content: `{"mime":"image/png"}`, captures: toolCaptures{visual: pngCapture()}})
			f.requirePicture(t, out.toolMsg)
			if out.toolMsg.ToolResult.Outcome != api.ToolResultOutcomeRejected || out.toolMsg.Origin != "" {
				t.Fatalf("refusal changed: outcome=%q origin=%q", out.toolMsg.ToolResult.Outcome, out.toolMsg.Origin)
			}
			if len(f.covers) != 0 {
				t.Fatalf("refused picture became the cover: %v", f.covers)
			}
		})
	}
}

// Content withheld by policy takes its picture with it.
func TestWithheldContentLeavesNoPicture(t *testing.T) {
	f := newVisualFixture(t, 4096, nil)
	run := toolInvocation{content: `{"mime":"image/png"}`, captures: toolCaptures{visual: pngCapture()}}
	run.replaceContent("Withheld.")
	out := f.loop.Batch.settleRejectedToolCall(t.Context(), f.session, f.session.ID, api.ToolCall{ID: "call-1", Name: "capture_page"}, "assistant", run)
	stored, err := f.store.ListTree(t.Context(), f.session.ID)
	if err != nil || len(stored) != 0 || out.toolMsg.ToolResult.Visual != nil {
		t.Fatalf("withheld picture was published: stored=%d result=%+v err=%v", len(stored), out.toolMsg.ToolResult, err)
	}
}
