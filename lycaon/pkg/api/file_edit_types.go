package api

import "slices"

// FileEditSource names the tool result list a file edit reference indexes.
type FileEditSource string

const (
	// FileEditSourceFileEdit indexes ToolResult.FileEdits.
	FileEditSourceFileEdit FileEditSource = "file_edit"
	// FileEditSourceOverlayPromotion indexes ToolResult.OverlayPromotion.Files.
	FileEditSourceOverlayPromotion FileEditSource = "overlay_promotion"
)

const (
	// MaxFileEdits bounds the files one result shows a diff for.
	MaxFileEdits = 64
	// MaxFileEditBytes bounds the before and after text one result retains;
	// retained text is screened before it is stored.
	MaxFileEditBytes = 512 << 10
)

// RecordFileEdit adds one landed text change to a result's edits and reports
// whether the result holds it. A result holds one edit per file, from the text
// before the call's first write to the text after its last: a write that
// unambiguously continues an earlier one, precedes a later one, or bridges both
// ends coalesces them before enforcing final bounds. Ambiguous repeated states
// are not merged arbitrarily. A file left as the call found it has no edit. An
// edit past the result's bounds is not held.
func RecordFileEdit(edits []FileEditSnapshot, edit FileEditSnapshot) ([]FileEditSnapshot, bool) {
	if fileEditUnchanged(edit) {
		return edits, true
	}
	var preds, succs []int
	for i := range edits {
		held := edits[i]
		if held.RootID != edit.RootID || held.Path != edit.Path {
			continue
		}
		if continuesFileEdit(held, edit) {
			preds = append(preds, i)
		}
		if continuesFileEdit(edit, held) {
			succs = append(succs, i)
		}
	}
	switch {
	case len(preds) == 1 && len(succs) == 1 && preds[0] == succs[0]:
		// Net reversal (A->B followed by B->A) leaves the file unchanged.
		return slices.Delete(edits, preds[0], preds[0]+1), true
	case len(preds) == 1 && len(succs) == 1:
		// Unambiguous bridge (A->B and C->D joined by B->C into A->D).
		p, s := preds[0], succs[0]
		keep, drop := min(p, s), max(p, s)
		merged := FileEditSnapshot{
			RootID:  edit.RootID,
			Path:    edit.Path,
			Before:  edits[p].Before,
			After:   edits[s].After,
			Deleted: edits[s].Deleted,
		}
		if fileEditUnchanged(merged) {
			edits = slices.Delete(edits, drop, drop+1)
			edits = slices.Delete(edits, keep, keep+1)
			return edits, true
		}
		total := fileEditTotalBytes(edits) - fileEditBytes(edits[keep]) - fileEditBytes(edits[drop]) + fileEditBytes(merged)
		if total > MaxFileEditBytes {
			edits = slices.Delete(edits, drop, drop+1)
			edits = slices.Delete(edits, keep, keep+1)
			return edits, false
		}
		edits[keep] = merged
		return slices.Delete(edits, drop, drop+1), true
	case len(preds) == 1 && len(succs) == 0:
		p := preds[0]
		merged := FileEditSnapshot{
			RootID:  edit.RootID,
			Path:    edit.Path,
			Before:  edits[p].Before,
			After:   edit.After,
			Deleted: edit.Deleted,
		}
		if fileEditUnchanged(merged) {
			return slices.Delete(edits, p, p+1), true
		}
		if fileEditTotalBytes(edits)-fileEditBytes(edits[p])+fileEditBytes(merged) > MaxFileEditBytes {
			return slices.Delete(edits, p, p+1), false
		}
		edits[p] = merged
		return edits, true
	case len(preds) == 0 && len(succs) == 1:
		s := succs[0]
		merged := FileEditSnapshot{
			RootID:  edit.RootID,
			Path:    edit.Path,
			Before:  edit.Before,
			After:   edits[s].After,
			Deleted: edits[s].Deleted,
		}
		if fileEditUnchanged(merged) {
			return slices.Delete(edits, s, s+1), true
		}
		if fileEditTotalBytes(edits)-fileEditBytes(edits[s])+fileEditBytes(merged) > MaxFileEditBytes {
			return slices.Delete(edits, s, s+1), false
		}
		edits[s] = merged
		return edits, true
	}
	if len(edits) >= MaxFileEdits || fileEditTotalBytes(edits)+fileEditBytes(edit) > MaxFileEditBytes {
		return edits, false
	}
	return append(edits, edit), true
}

// continuesFileEdit reports whether next was written against the text first left.
func continuesFileEdit(first, next FileEditSnapshot) bool {
	if first.Deleted {
		return next.Before == nil
	}
	return next.Before != nil && *next.Before == first.After
}

func fileEditUnchanged(edit FileEditSnapshot) bool {
	if edit.Before == nil {
		return edit.Deleted
	}
	return !edit.Deleted && *edit.Before == edit.After
}

func fileEditBytes(edit FileEditSnapshot) int {
	size := len(edit.After)
	if edit.Before != nil {
		size += len(*edit.Before)
	}
	return size
}

func fileEditTotalBytes(edits []FileEditSnapshot) int {
	total := 0
	for _, held := range edits {
		total += fileEditBytes(held)
	}
	return total
}
