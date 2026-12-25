package messageview

import (
	"github.com/lycaon/lycaon/internal/sourcecomparison"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"slices"
)

// File edit bodies stay in recorded history; transcript projections carry references.
func projectFileEdits(msg api.Message) api.Message {
	out := msg
	out.ToolCalls = slices.Clone(msg.ToolCalls)
	for i := range out.ToolCalls {
		call := &out.ToolCalls[i]
		if toolcontract.ChangesFiles(call.Name) {
			call.Args = sourcePresentationArgs(call.Args)
		}
	}
	if msg.ToolResult == nil {
		return out
	}
	result := *msg.ToolResult
	if len(result.FileEdits) > 0 {
		result.ToolArgs = sourcePresentationArgs(result.ToolArgs)
		result.FileEditPreviews = previews(msg.ID, result.ToolCallID, api.FileEditSourceFileEdit, result.FileEdits)
		result.FileEdits = nil
	}
	if result.OverlayPromotion != nil {
		result.PromotionPreviews = previews(msg.ID, result.ToolCallID, api.FileEditSourceOverlayPromotion, result.OverlayPromotion.Files)
		result.FileEditsOmitted += result.OverlayPromotion.FilesOmitted
		result.OverlayPromotion = nil
	}
	out.ToolResult = &result
	return out
}

// withFileEdits puts the edit bodies of the screened message back into its view.
func withFileEdits(view, screened api.Message) api.Message {
	for i := range view.ToolCalls {
		view.ToolCalls[i].Args = screened.ToolCalls[i].Args
	}
	if view.ToolResult != nil {
		result := *view.ToolResult
		result.ToolArgs = screened.ToolResult.ToolArgs
		result.FileEdits = screened.ToolResult.FileEdits
		result.OverlayPromotion = screened.ToolResult.OverlayPromotion
		result.FileEditsOmitted = screened.ToolResult.FileEditsOmitted
		view.ToolResult = &result
	}
	return view
}

// previews summarizes one list of a tool result's edits, each addressed by its place in that list.
func previews(messageID, toolCallID string, source api.FileEditSource, edits []api.FileEditSnapshot) []api.FileEditPreview {
	out := make([]api.FileEditPreview, 0, len(edits))
	for i, edit := range edits {
		out = append(out, fileEditPreview(edit, api.FileEditReference{MessageID: messageID, ToolCallID: toolCallID, Source: source, Index: i}))
	}
	return out
}

func fileEditPreview(edit api.FileEditSnapshot, ref api.FileEditReference) api.FileEditPreview {
	before := ""
	if edit.Before != nil {
		before = *edit.Before
	}
	preview := api.FileEditPreview{Path: edit.Path, RootID: edit.RootID, Checkout: edit.Checkout, Reference: ref, BeforeSHA256: sourcecomparison.Hash(before), AfterSHA256: sourcecomparison.Hash(edit.After), Created: edit.Before == nil, Deleted: edit.Deleted}
	added, removed, err := sourcecomparison.Counts(before, edit.After)
	if err == nil {
		preview.Added, preview.Removed = added, removed
	}
	return preview
}

// Source bodies are read through the comparison; raw argument inspection uses the retained tool record.
func sourcePresentationArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for key, value := range args {
		switch key {
		case "content", "old_string", "new_string", "patch":
			continue
		}
		out[key] = value
	}
	return out
}
