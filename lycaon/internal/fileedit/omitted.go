package fileedit

import (
	"crypto/sha256"
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// Key identifies one file within a result's edits.
type Key struct {
	RootID string
	Path   string
}

type textState struct {
	present bool
	hash    [32]byte
}

func beforeStateOf(text *string) textState {
	if text == nil {
		return textState{}
	}
	return textState{present: true, hash: sha256.Sum256([]byte(*text))}
}

func afterStateOf(after string, deleted bool) textState {
	if deleted {
		return textState{}
	}
	return textState{present: true, hash: sha256.Sum256([]byte(after))}
}

func continuesEdit(first, next api.FileEditSnapshot) bool {
	if first.Deleted {
		return next.Before == nil
	}
	return next.Before != nil && *next.Before == first.After
}

type omittedSpan struct {
	first     textState
	last      textState
	committed bool
}

// Omitted tracks files omitted from a bounded edit list so each distinct
// changed file is counted once, later edits for an omitted file are not
// re-added, and a file returned to its original text is no longer counted.
type Omitted struct {
	spans map[Key]omittedSpan
}

// Len reports how many uncommitted omitted file identities are currently tracked.
func (o *Omitted) Len() int {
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
func (o *Omitted) TakeCommitted() Omitted {
	if o == nil || len(o.spans) == 0 {
		return Omitted{}
	}
	var taken map[Key]omittedSpan
	for key, span := range o.spans {
		if span.committed {
			continue
		}
		if taken == nil {
			taken = make(map[Key]omittedSpan)
		}
		taken[key] = span
		span.committed = true
		o.spans[key] = span
	}
	return Omitted{spans: taken}
}

// Record records edit into edits and omitted using api.RecordFileEdit,
// enforcing count-once omission tracking per (RootID, Path).
func (o *Omitted) Record(edits []api.FileEditSnapshot, omitted int, edit api.FileEditSnapshot) ([]api.FileEditSnapshot, int) {
	key := Key{RootID: edit.RootID, Path: edit.Path}
	editFirst := beforeStateOf(edit.Before)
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
	// Capture the coalesced span in case api.RecordFileEdit evicts a held edit on overflow.
	span := omittedSpan{first: editFirst, last: editLast}
	var preds, succs []int
	for i, held := range edits {
		if held.RootID != edit.RootID || held.Path != edit.Path {
			continue
		}
		if continuesEdit(held, edit) {
			preds = append(preds, i)
		}
		if continuesEdit(edit, held) {
			succs = append(succs, i)
		}
	}
	switch {
	case len(preds) == 1 && len(succs) == 1 && preds[0] != succs[0]:
		span = omittedSpan{
			first: beforeStateOf(edits[preds[0]].Before),
			last:  afterStateOf(edits[succs[0]].After, edits[succs[0]].Deleted),
		}
	case len(preds) == 1 && len(succs) == 0:
		span = omittedSpan{first: beforeStateOf(edits[preds[0]].Before), last: editLast}
	case len(preds) == 0 && len(succs) == 1:
		span = omittedSpan{first: editFirst, last: afterStateOf(edits[succs[0]].After, edits[succs[0]].Deleted)}
	}
	var held bool
	if edits, held = api.RecordFileEdit(edits, edit); !held {
		if o.spans == nil {
			o.spans = make(map[Key]omittedSpan)
		}
		o.spans[key] = span
		omitted++
	}
	return edits, omitted
}

// Merge folds another tracker's uncommitted omitted files and count (or signed
// delta from a delayed batch) into o without double-counting identities already
// held or omitted.
func (o *Omitted) Merge(edits []api.FileEditSnapshot, omitted int, other *Omitted, otherOmitted int) ([]api.FileEditSnapshot, int) {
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
			default:
				continue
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
		disconnectedHeld := false
		for i := range edits {
			if edits[i].RootID != key.RootID || edits[i].Path != key.Path {
				continue
			}
			heldSpan := omittedSpan{first: beforeStateOf(edits[i].Before), last: afterStateOf(edits[i].After, edits[i].Deleted)}
			switch {
			case heldSpan.last == otherSpan.first:
				combined = omittedSpan{first: heldSpan.first, last: otherSpan.last}
			case otherSpan.last == heldSpan.first:
				combined = omittedSpan{first: otherSpan.first, last: heldSpan.last}
			default:
				disconnectedHeld = true
			}
			if !disconnectedHeld {
				edits = slices.Delete(edits, i, i+1)
			}
			break
		}
		if disconnectedHeld {
			continue
		}
		if combined.first == combined.last {
			continue
		}
		if o.spans == nil {
			o.spans = make(map[Key]omittedSpan)
		}
		o.spans[key] = combined
		omitted++
	}
	return edits, omitted
}
