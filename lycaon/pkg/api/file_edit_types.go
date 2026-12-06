package api

import (
	"crypto/sha256"
	"slices"
)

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

// FileEditKey identifies one file within a result's edits.
type FileEditKey struct {
	RootID string
	Path   string
}

type fileTextState struct {
	present bool
	hash    [32]byte
}

func textStateOf(text *string) fileTextState {
	if text == nil {
		return fileTextState{}
	}
	return fileTextState{present: true, hash: sha256.Sum256([]byte(*text))}
}

func afterStateOf(after string, deleted bool) fileTextState {
	if deleted {
		return fileTextState{}
	}
	return fileTextState{present: true, hash: sha256.Sum256([]byte(after))}
}

type omittedFileSpan struct {
	first     fileTextState
	last      fileTextState
	committed bool
}

// OmittedFileEdits tracks files omitted from a bounded edit list so each
// distinct changed file is counted once, later edits for an omitted file are
// not re-added, and a file returned to its original text is no longer counted.
type OmittedFileEdits struct {
	spans map[FileEditKey]omittedFileSpan
}

// Len reports how many uncommitted omitted file identities are currently tracked.
func (o *OmittedFileEdits) Len() int {
	if o == nil {
		return 0
	}
	n := 0
	for _, span := range o.spans {
		if !span.committed {
			n++
		}
	}
	return n
}

// TakeCommitted extracts uncommitted omitted-file spans for delivery while
// retaining all omitted identities as committed so later edits to those paths
// are neither re-added nor double-counted, and a delayed return to original
// text yields a negative omitted delta.
func (o *OmittedFileEdits) TakeCommitted() OmittedFileEdits {
	if o == nil || len(o.spans) == 0 {
		return OmittedFileEdits{}
	}
	var taken map[FileEditKey]omittedFileSpan
	for key, span := range o.spans {
		if span.committed {
			continue
		}
		if taken == nil {
			taken = make(map[FileEditKey]omittedFileSpan)
		}
		taken[key] = span
		span.committed = true
		o.spans[key] = span
	}
	return OmittedFileEdits{spans: taken}
}

// Record records edit into edits and omitted using RecordFileEdit, enforcing
// count-once omission tracking per (RootID, Path).
func (o *OmittedFileEdits) Record(edits []FileEditSnapshot, omitted int, edit FileEditSnapshot) ([]FileEditSnapshot, int) {
	key := FileEditKey{RootID: edit.RootID, Path: edit.Path}
	editFirst := textStateOf(edit.Before)
	editLast := afterStateOf(edit.After, edit.Deleted)
	if span, ok := o.spans[key]; ok {
		switch {
		case span.last == editFirst:
			span.last = editLast
		case editLast == span.first:
			span.first = editFirst
		default:
			return edits, omitted
		}
		if span.first == span.last {
			delete(o.spans, key)
			omitted--
		} else {
			o.spans[key] = span
		}
		return edits, omitted
	}
	// Capture the coalesced span in case RecordFileEdit evicts a held edit on overflow.
	span := omittedFileSpan{first: editFirst, last: editLast}
	for _, held := range edits {
		if held.RootID != edit.RootID || held.Path != edit.Path {
			continue
		}
		switch {
		case continuesFileEdit(held, edit):
			span = omittedFileSpan{first: textStateOf(held.Before), last: editLast}
		case continuesFileEdit(edit, held):
			span = omittedFileSpan{first: editFirst, last: afterStateOf(held.After, held.Deleted)}
		default:
			continue
		}
		break
	}
	var held bool
	if edits, held = RecordFileEdit(edits, edit); !held {
		if o.spans == nil {
			o.spans = make(map[FileEditKey]omittedFileSpan)
		}
		o.spans[key] = span
		omitted++
	}
	return edits, omitted
}

// Merge folds another tracker's uncommitted omitted files and count (or signed
// delta from a delayed batch) into o without double-counting identities already
// held or omitted.
func (o *OmittedFileEdits) Merge(edits []FileEditSnapshot, omitted int, other *OmittedFileEdits, otherOmitted int) ([]FileEditSnapshot, int) {
	if untracked := otherOmitted - other.Len(); untracked != 0 {
		omitted += untracked
	}
	if other == nil || len(other.spans) == 0 {
		return edits, omitted
	}
	for key, otherSpan := range other.spans {
		if otherSpan.committed {
			continue
		}
		if span, ok := o.spans[key]; ok {
			switch {
			case span.last == otherSpan.first:
				span.last = otherSpan.last
			case otherSpan.last == span.first:
				span.first = otherSpan.first
			}
			if span.first == span.last {
				delete(o.spans, key)
				omitted--
			} else {
				o.spans[key] = span
			}
			continue
		}
		combined := otherSpan
		for i := range edits {
			if edits[i].RootID != key.RootID || edits[i].Path != key.Path {
				continue
			}
			heldSpan := omittedFileSpan{first: textStateOf(edits[i].Before), last: afterStateOf(edits[i].After, edits[i].Deleted)}
			switch {
			case heldSpan.last == otherSpan.first:
				combined = omittedFileSpan{first: heldSpan.first, last: otherSpan.last}
			case otherSpan.last == heldSpan.first:
				combined = omittedFileSpan{first: otherSpan.first, last: heldSpan.last}
			}
			edits = slices.Delete(edits, i, i+1)
			break
		}
		if combined.first == combined.last {
			continue
		}
		if o.spans == nil {
			o.spans = make(map[FileEditKey]omittedFileSpan)
		}
		o.spans[key] = combined
		omitted++
	}
	return edits, omitted
}

// RecordFileEdit adds one landed text change to a result's edits and reports
// whether the result holds it. A result holds one edit per file, from the text
// before the call's first write to the text after its last: a write that
// continues an earlier one, or that an earlier one continues, extends that
// edit. A file left as the call found it has no edit. An edit past the result's
// bounds is not held.
func RecordFileEdit(edits []FileEditSnapshot, edit FileEditSnapshot) ([]FileEditSnapshot, bool) {
	for i := range edits {
		held := &edits[i]
		if held.RootID != edit.RootID || held.Path != edit.Path {
			continue
		}
		switch {
		case continuesFileEdit(*held, edit):
			held.After, held.Deleted = edit.After, edit.Deleted
		case continuesFileEdit(edit, *held):
			held.Before = edit.Before
		default:
			continue
		}
		if fileEditUnchanged(*held) {
			return slices.Delete(edits, i, i+1), true
		}
		if fileEditTotalBytes(edits) > MaxFileEditBytes {
			return slices.Delete(edits, i, i+1), false
		}
		return edits, true
	}
	if fileEditUnchanged(edit) {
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
