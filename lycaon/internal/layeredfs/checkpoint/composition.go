package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"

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

// Composition is what the target roots would hold once checkpoints were promoted
// one after the other. It merges as a promotion does and writes nothing. It is
// for one caller at a time.
type Composition struct {
	previewer *Promoter
	tree      *plannedTree
	limits    CompositionLimits
	files     int
	bytes     int64
}

// Compose starts a composition on the promoter's targets as they are now.
func (pr *Promoter) Compose(limits CompositionLimits) *Composition {
	tree := newPlannedTree(pr.targets)
	return &Composition{previewer: &Promoter{cfg: pr.cfg, targets: pr.targets, view: tree}, tree: tree, limits: limits}
}

// Add promotes a checkpoint onto what the composition holds and returns that
// promotion's preview. With a conflict in it, the composition stays as it was.
// After an error it is not usable.
func (c *Composition) Add(m Manifest) (*PromotionPreview, error) {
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
	preview, err := c.previewer.previewManifest(m, nil)
	if err != nil || len(preview.Conflicts) > 0 {
		return preview, err
	}
	c.files, c.bytes = files, bytes
	c.tree.disk.holdRoots()
	defer c.tree.disk.releaseRoots()
	for i := range preview.PlannedChanges {
		change := &preview.PlannedChanges[i]
		switch {
		case final[change.Path] != "" && final[change.Path] == change.MergedSHA256:
			// The store holds the result's own content.
			change.MergedBytes = nil
		case change.MergedSHA256 != "" && change.MergedBytes == nil:
			change.MergedBytes = []byte{}
		}
		if err := c.tree.apply(*change); err != nil {
			return nil, fmt.Errorf("compose %s: %w", pathKey(change.Path), err)
		}
	}
	return preview, nil
}

// ComposedChange is one place where the composition differs from the targets.
type ComposedChange struct {
	Path layeredfs.QualifiedPath
	// Kind is absent for a removal.
	Kind       layeredfs.EntryKind
	Mode       fs.FileMode
	Size       int64
	SHA256     string
	LinkTarget string
	Xattrs     map[string][]byte
	node       *plannedNode
}

// Changes lists every place where the composition differs from the targets, a
// directory before what is in it. A removed directory is listed with every entry it held.
func (c *Composition) Changes() ([]ComposedChange, error) {
	c.tree.disk.holdRoots()
	defer c.tree.disk.releaseRoots()
	var out []ComposedChange
	for _, key := range slices.Sorted(maps.Keys(c.tree.nodes)) {
		node := c.tree.nodes[key]
		before, err := c.tree.onDisk(node.path)
		if err != nil {
			return nil, err
		}
		if !node.leaves(before) {
			out = append(out, ComposedChange{
				Path: node.path, Kind: node.state.Kind, Mode: node.state.Mode, Size: node.state.Size,
				SHA256: node.state.SHA256, LinkTarget: node.state.LinkTarget, Xattrs: node.xattrs, node: node,
			})
		}
		if before.Kind == layeredfs.EntryDirectory && (node.emptied || node.state.Kind != layeredfs.EntryDirectory) {
			if out, err = c.removedBelow(out, node.path); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// leaves reports whether the place still is what the targets hold there.
// Extended attributes are not observed, so a node that sets some never is.
func (n *plannedNode) leaves(before TargetObservation) bool {
	if n.state.Kind != before.Kind || len(n.xattrs) > 0 {
		return false
	}
	if n.state.Kind == layeredfs.EntryDirectory {
		return n.state.Mode.Perm() == before.Mode.Perm()
	}
	return sameTargetObservation(n.state, before)
}

func (c *Composition) removedBelow(out []ComposedChange, directory layeredfs.QualifiedPath) ([]ComposedChange, error) {
	names, err := c.tree.disk.childNames(directory)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		child := layeredfs.QualifiedPath{RootID: directory.RootID, Rel: filepath.Join(directory.Rel, name)}
		node, _, err := c.tree.lookup(child)
		if err != nil {
			return nil, err
		}
		if node != nil {
			// It has an entry of its own.
			continue
		}
		before, err := c.tree.onDisk(child)
		if err != nil {
			return nil, err
		}
		out = append(out, ComposedChange{Path: child, Kind: layeredfs.EntryAbsent})
		if before.Kind == layeredfs.EntryDirectory {
			if out, err = c.removedBelow(out, child); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Content returns the bytes of a changed regular file.
func (c *Composition) Content(change ComposedChange) ([]byte, error) {
	if change.node == nil || change.Kind != layeredfs.EntryRegular {
		return nil, errors.New("checkpoint: the change has no content")
	}
	return c.tree.content(change.node)
}
