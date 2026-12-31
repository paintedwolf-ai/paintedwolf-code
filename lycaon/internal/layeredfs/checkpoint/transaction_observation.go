package checkpoint

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// LandedEntry is the file or link at one end of a promotion. The body is
// the immutable input to the writer. Links carry their own text.
type LandedEntry struct {
	Kind       layeredfs.EntryKind
	Body       []byte
	SHA256     string
	Size       int64
	LinkTarget string
}

type LandedChange struct{ Before, After LandedEntry }

func (image targetImage) landedEntry() LandedEntry {
	return LandedEntry{Kind: image.Kind, Body: image.body, SHA256: image.SHA256, Size: image.Size, LinkTarget: image.LinkTarget}
}

// Verify the published result before closing it. The record comes from the
// transaction, never from the destination of a link or a later writer.
func (txn *Transaction) observeLanding() error {
	var changes map[string]LandedChange
	if txn.cfg.ReadLanded != nil {
		changes = make(map[string]LandedChange)
	}
	for _, target := range txn.journal.Targets {
		after := target.After
		name, asked := txn.requested[target.Path]
		if !asked {
			continue
		}
		current, err := txn.captureTarget(target.Path)
		if err != nil {
			return err
		}
		after.Mode = after.workingMode()
		if !sameTarget(current, after) {
			return fmt.Errorf("%w: %s", ErrStalePreviewTargetChanged, pathKey(target.Path))
		}
		if changes == nil {
			continue
		}
		before := target.Before
		if before.Kind == layeredfs.EntryRegular {
			before.body, err = readOriginalBody(txn.originalsDir(), before.SHA256)
			if err != nil {
				return err
			}
		}
		changes[name] = LandedChange{Before: before.landedEntry(), After: after.landedEntry()}
	}
	if changes != nil {
		return txn.cfg.ReadLanded(changes)
	}
	return nil
}
