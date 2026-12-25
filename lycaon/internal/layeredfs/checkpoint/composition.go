package checkpoint

import (
	"context"
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// CompositionLimits bounds the changes one composition takes in. Its memory
// stays within them, whatever the size of the project.
type CompositionLimits struct {
	Files int
	Bytes int64
}

// CompositionTooLargeError says how large a composition would have become.
type CompositionTooLargeError struct {
	Files int
	Bytes int64
	Limit CompositionLimits
}

func (e *CompositionTooLargeError) Error() string {
	return fmt.Sprintf("checkpoint: composing %d files with %d bytes exceeds the limit of %d files and %d bytes",
		e.Files, e.Bytes, e.Limit.Files, e.Limit.Bytes)
}

// Composition is what the target roots would hold once results were promoted
// one after the other. It merges as a promotion does and writes nothing. It is
// for one caller at a time, together with its forks.
type Composition struct {
	tree   *plannedTree
	limits CompositionLimits
	files  int
	bytes  int64
}

// NewComposition starts a composition on target roots as they are now.
func NewComposition(roots map[string]string, limits CompositionLimits) *Composition {
	return &Composition{tree: newPlannedTree(&promotionTargets{roots: maps.Clone(roots), ops: &SourceOps{}}), limits: limits}
}

// Fork returns a composition that goes on from what c holds and leaves c as it
// is. What either reads of the roots, both know.
func (c *Composition) Fork() *Composition {
	fork := *c
	fork.tree = c.tree.fork()
	return &fork
}

// Preview says what promoting a result onto the composition would do. The
// manifest's contents are read through from.
func (c *Composition) Preview(ctx context.Context, m Manifest, from Contents) (*PromotionPreview, error) {
	m.SourceObservations = nil
	previewer := &Promoter{cfg: PromoterConfig{TargetRoots: c.tree.disk.roots}, contents: from, targets: c.tree.disk, view: c.tree}
	return previewer.PreviewManifest(ctx, m, nil)
}

// Add promotes a result onto what the composition holds and returns that
// promotion's preview. With a conflict in it, the composition stays as it was.
// After an error it is not usable.
func (c *Composition) Add(ctx context.Context, m Manifest, from Contents) (*PromotionPreview, error) {
	final := make(map[layeredfs.QualifiedPath]string, len(m.Entries))
	files, bytes := c.files+len(m.Entries), c.bytes
	for _, entry := range m.Entries {
		if entry.Kind == layeredfs.EntryRegular && !entry.Deleted {
			final[entry.Path] = entry.Final.SHA256
			bytes += entry.Final.Size
		}
	}
	if files > c.limits.Files || bytes > c.limits.Bytes {
		return nil, &CompositionTooLargeError{Files: files, Bytes: bytes, Limit: c.limits}
	}
	preview, err := c.Preview(ctx, m, from)
	if err != nil || len(preview.Conflicts) > 0 {
		return preview, err
	}
	c.files, c.bytes = files, bytes
	c.tree.disk.holdRoots()
	defer c.tree.disk.releaseRoots()
	for i := range preview.PlannedChanges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		change := &preview.PlannedChanges[i]
		var held Contents
		if final[change.Path] != "" && final[change.Path] == change.MergedSHA256 {
			held = from
		}
		if err := c.tree.apply(*change, held); err != nil {
			return nil, fmt.Errorf("compose %s: %w", pathKey(change.Path), err)
		}
	}
	return preview, nil
}
