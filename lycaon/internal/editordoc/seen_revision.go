package editordoc

import (
	"context"
	"strings"
)

// A completed save advances the revision and the saved base, not the text, and a
// move of the file advances the revision and the path. A caller at an earlier
// revision has therefore seen what the document holds when only moves and saves
// of text it had seen came after.

// textSeenAt reports whether the document still holds the text it held at
// revision. A save whose receipt no longer names its revision is no evidence.
func (c saveCommitter) textSeenAt(ctx context.Context, d *Document, revision int64) (bool, error) {
	reached := d.Revision
	passMoves := func() {
		for reached > revision && c.s.moved.at(d.ID, reached) {
			reached--
		}
	}
	passMoves()
	if revision >= reached {
		return revision == reached, nil
	}
	err := c.s.store.visitCompletedSaves(ctx, d.ID, func(m *Mutation) (bool, error) {
		if strings.TrimSpace(m.ResponseJSON) == "" {
			return false, nil
		}
		saved, err := decodeMutationResponse(m)
		if err != nil || saved.Revision != reached {
			return false, err
		}
		reached--
		passMoves()
		return reached > revision, nil
	})
	return reached == revision, err
}

// baseSeenBy reports whether the saves between the pinned base and the current
// one all published text the pinned revision already contained.
func (c saveCommitter) baseSeenBy(ctx context.Context, current, pinned *Document) (bool, error) {
	base, seen := publishedBase(current), publishedBase(pinned)
	if base == seen {
		return true, nil
	}
	err := c.s.store.visitCompletedSaves(ctx, current.ID, func(m *Mutation) (bool, error) {
		if m.DraftRevision > pinned.Revision || m.AfterSHA256 != base {
			return false, nil
		}
		base = m.ExpectedSHA256
		return base != seen, nil
	})
	return base == seen, err
}

// publishedBase is the file a document's text sits on; none when it is absent.
func publishedBase(d *Document) string {
	if d.Absent {
		return ""
	}
	return d.BaseSHA256
}

// onBase puts a pinned text on the file and the base the document has now.
func (d *Document) onBase(current *Document) {
	d.BranchID, d.RootID, d.Path = current.BranchID, current.RootID, current.Path
	d.FileID, d.Absent = current.FileID, current.Absent
	d.BaseContent, d.BaseSHA256, d.SizeBytes = current.BaseContent, current.BaseSHA256, current.SizeBytes
	d.BaseEOL, d.BaseMixedEOL = current.BaseEOL, current.BaseMixedEOL
}
