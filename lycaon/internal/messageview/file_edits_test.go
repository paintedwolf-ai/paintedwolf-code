package messageview

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTranscriptFileEditsCarryReferencesWithoutMutatingHistory(t *testing.T) {
	before := strings.Repeat("private source line\n", 1000)
	msg := api.Message{ID: "message", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "write",
		FileEdits:        []api.FileEditSnapshot{{Path: "a.go", Before: &before, After: before + "new\n"}, {Path: "b.go", After: "created\n"}},
		FileEditsOmitted: 3,
		OverlayPromotion: &api.OverlayPromotion{Files: []api.FileEditSnapshot{{Path: "c.go", After: "one\n"}, {Path: "d.go", After: "two\n"}}},
	}}
	view := TranscriptMessage(msg)
	projected := view.ToolResult
	if projected.FileEdits != nil || projected.OverlayPromotion != nil || len(projected.FileEditPreviews) != 2 || len(projected.PromotionPreviews) != 2 || projected.FileEditsOmitted != 3 {
		t.Fatalf("file edit projection = %+v", projected)
	}
	preview := projected.FileEditPreviews[0]
	if preview.Added != 1 || preview.Removed != 0 || preview.Reference.MessageID != msg.ID || preview.Reference.ToolCallID != "write" {
		t.Fatalf("preview = %+v", preview)
	}
	// Each list is addressed from zero by its own source.
	for source, previews := range map[api.FileEditSource][]api.FileEditPreview{
		api.FileEditSourceFileEdit: projected.FileEditPreviews, api.FileEditSourceOverlayPromotion: projected.PromotionPreviews,
	} {
		for i, item := range previews {
			if item.Reference.Source != source || item.Reference.Index != i {
				t.Fatalf("%s preview %d is addressed as %+v", source, i, item.Reference)
			}
		}
	}
	raw, err := json.Marshal(view)
	testutil.FailErr(t, "encode transcript", err)
	if strings.Contains(string(raw), "private source line") || len(raw) > 2000 {
		t.Fatalf("source bodies reached transcript (%d bytes)", len(raw))
	}
	if len(msg.ToolResult.FileEdits) != 2 || msg.ToolResult.FileEdits[0].After != before+"new\n" {
		t.Fatal("stored history changed")
	}
	again := TranscriptMessage(view)
	if len(again.ToolResult.FileEditPreviews) != 2 || again.ToolResult.FileEditPreviews[0].Reference != preview.Reference {
		t.Fatal("projecting a live replay changed its reference")
	}
}

func TestTranscriptPromotionFilesOmittedJoinsFileEditsOmittedOnce(t *testing.T) {
	msg := api.Message{ID: "promote-msg", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
		Tool:             "promote_overlay",
		ToolCallID:       "promote-1",
		FileEditsOmitted: 2,
		OverlayPromotion: &api.OverlayPromotion{
			Files:        []api.FileEditSnapshot{},
			FilesOmitted: 7,
		},
	}}
	view := TranscriptMessage(msg)
	projected := view.ToolResult
	if projected.OverlayPromotion != nil || len(projected.PromotionPreviews) != 0 || projected.FileEditsOmitted != 9 {
		t.Fatalf("projected = %+v, want nil OverlayPromotion, 0 previews, FileEditsOmitted=9", projected)
	}
	var changed *api.ActionFact
	if projected.Action != nil {
		for i := range projected.Action.Facts {
			if projected.Action.Facts[i].Kind == api.ActionFactChanged {
				changed = &projected.Action.Facts[i]
				break
			}
		}
	}
	if changed == nil || changed.Files != 9 {
		t.Fatalf("action changed fact = %+v, want Files=9", changed)
	}
	// Re-projecting the projected message is idempotent and does not double-count.
	again := TranscriptMessage(view)
	if again.ToolResult.FileEditsOmitted != 9 {
		t.Fatalf("re-projected FileEditsOmitted = %d, want 9", again.ToolResult.FileEditsOmitted)
	}
	// Original stored message is untouched.
	if msg.ToolResult.FileEditsOmitted != 2 || msg.ToolResult.OverlayPromotion == nil || msg.ToolResult.OverlayPromotion.FilesOmitted != 7 {
		t.Fatalf("stored message mutated: %+v", msg.ToolResult)
	}
}

func TestTranscriptFileEditsPreserveCheckoutLocation(t *testing.T) {
	checkout := &api.FileEditCheckout{WorktreeID: "wt-1", RootID: "root-a", Path: "pkg/service.go"}
	msg := api.Message{ID: "edit-msg", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
		ToolCallID: "write-checkout",
		FileEdits: []api.FileEditSnapshot{{
			Path:     "pkg/service.go",
			Checkout: checkout,
			After:    "package service\n",
		}},
	}}
	view := TranscriptMessage(msg)
	if len(view.ToolResult.FileEditPreviews) != 1 {
		t.Fatalf("FileEditPreviews len = %d, want 1", len(view.ToolResult.FileEditPreviews))
	}
	got := view.ToolResult.FileEditPreviews[0].Checkout
	if got == nil || *got != *checkout {
		t.Fatalf("projected Checkout = %#v, want %#v", got, checkout)
	}
	raw, err := json.Marshal(view)
	testutil.FailErr(t, "marshal checkout preview", err)
	var restored api.Message
	testutil.FailErr(t, "unmarshal checkout preview", json.Unmarshal(raw, &restored))
	if len(restored.ToolResult.FileEditPreviews) != 1 || restored.ToolResult.FileEditPreviews[0].Checkout == nil || *restored.ToolResult.FileEditPreviews[0].Checkout != *checkout {
		t.Fatalf("round-tripped Checkout = %#v, want %#v", restored.ToolResult.FileEditPreviews, checkout)
	}
}

func TestTranscriptFileEditsReferenceIndicesAfterBridging(t *testing.T) {
	aBefore, bBefore, cBefore := "A\n", "B\n", "C\n"
	var edits []api.FileEditSnapshot
	var held bool
	for _, snap := range []api.FileEditSnapshot{
		{RootID: "r1", Path: "a.go", Before: &aBefore, After: "B\n"},
		{RootID: "r1", Path: "b.go", After: "new\n"},
		{RootID: "r1", Path: "a.go", Before: &cBefore, After: "D\n"},
		{RootID: "r1", Path: "a.go", Before: &bBefore, After: "C\n"},
	} {
		edits, held = api.RecordFileEdit(edits, snap)
		if !held {
			t.Fatalf("edit %s not held", snap.Path)
		}
	}
	if len(edits) != 2 || edits[0].Path != "a.go" || edits[1].Path != "b.go" {
		t.Fatalf("coalesced edits = %+v, want [a.go, b.go]", edits)
	}
	msg := api.Message{ID: "bridge-msg", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
		ToolCallID: "bridge-call",
		FileEdits:  edits,
	}}
	view := TranscriptMessage(msg)
	previews := view.ToolResult.FileEditPreviews
	if len(previews) != 2 {
		t.Fatalf("FileEditPreviews len = %d, want 2", len(previews))
	}
	for i, wantPath := range []string{"a.go", "b.go"} {
		if previews[i].Path != wantPath || previews[i].Reference.Index != i || previews[i].Reference.Source != api.FileEditSourceFileEdit {
			t.Fatalf("preview[%d] = %+v, want path=%q index=%d", i, previews[i], wantPath, i)
		}
	}
}
