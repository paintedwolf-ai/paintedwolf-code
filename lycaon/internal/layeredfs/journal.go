package layeredfs

import (
	"fmt"
	"io/fs"
	"sort"
	"time"
)

// JournalOpKind identifies a structured mutation operation in the versioned journal.
type JournalOpKind string

const (
	JournalOpCreate      JournalOpKind = "create"
	JournalOpWrite       JournalOpKind = "write"
	JournalOpTruncate    JournalOpKind = "truncate"
	JournalOpUnlink      JournalOpKind = "unlink"
	JournalOpRename      JournalOpKind = "rename"
	JournalOpRenameOver  JournalOpKind = "rename_over"
	JournalOpReplaceDir  JournalOpKind = "replace_dir"
	JournalOpMkdir       JournalOpKind = "mkdir"
	JournalOpHardLink    JournalOpKind = "hard_link"
	JournalOpSymlink     JournalOpKind = "symlink"
	JournalOpMknod       JournalOpKind = "mknod"
	JournalOpSetAttr     JournalOpKind = "setattr"
	JournalOpSetXattr    JournalOpKind = "setxattr"
	JournalOpRemoveXattr JournalOpKind = "removexattr"
)

// JournalOperation represents one structured operation recorded in the engine journal.
type JournalOperation struct {
	Seq        uint64         `json:"seq"`
	Kind       JournalOpKind  `json:"kind"`
	Path       QualifiedPath  `json:"path"`
	SourcePath *QualifiedPath `json:"source_path,omitempty"`
	NodeID     NodeID         `json:"node_id,omitempty"`
	Generation Generation     `json:"generation,omitempty"`
	EntryKind  EntryKind      `json:"entry_kind,omitempty"`
	Mode       fs.FileMode    `json:"mode,omitempty"`
	Size       int64          `json:"size,omitempty"`
	Timestamp  time.Time      `json:"timestamp"`
}

// ChangeFinalAttr carries the final state metadata and hard-link membership for a changed entry.
type ChangeFinalAttr struct {
	Mode          fs.FileMode       `json:"mode,omitempty"`
	Size          int64             `json:"size,omitempty"`
	ModTime       time.Time         `json:"mod_time,omitempty"`
	SHA256        string            `json:"sha256,omitempty"`
	LinkTarget    string            `json:"link_target,omitempty"`
	HardLinkGroup string            `json:"hard_link_group,omitempty"`
	HardLinkPaths []QualifiedPath   `json:"hard_link_paths,omitempty"`
	Xattrs        map[string][]byte `json:"xattrs,omitempty"`
}

// ChangeEntry describes the net logical or physical state of one touched path in the view.
type ChangeEntry struct {
	// Origin is the live node's starting name. A checkpoint needs only the final changes.
	Origin     QualifiedPath `json:"-"`
	Path       QualifiedPath `json:"path"`
	NodeID     NodeID        `json:"node_id,omitempty"`
	Generation Generation    `json:"generation,omitempty"`
	// Writes counts the content changes of the node while the view is open. Unlike its times, no program can set it.
	Writes            uint64          `json:"-"`
	Kind              EntryKind       `json:"kind"`
	PhysicalCopyUp    bool            `json:"physical_copy_up"`
	LogicalChange     bool            `json:"logical_change"`
	ContentChanged    bool            `json:"content_changed"`
	MetadataChanged   bool            `json:"metadata_changed"`
	Deleted           bool            `json:"deleted"`
	DirectoryReplaced bool            `json:"directory_replaced"`
	Final             ChangeFinalAttr `json:"final,omitempty"`
	Base              BaseCapture     `json:"base"`
}

// JournalSnapshot is the versioned serializable representation of a view's mutation journal and bases.
type JournalSnapshot struct {
	FormatVersion int                    `json:"format_version"`
	ViewID        string                 `json:"view_id"`
	Operations    []JournalOperation     `json:"operations"`
	Changes       []ChangeEntry          `json:"changes"`
	Bases         map[string]BaseCapture `json:"bases"`
}

func recordJournalLocked(c *Core, kind JournalOpKind, path QualifiedPath, srcPath *QualifiedPath, node *privateNode, size int64) {
	c.state.seq.nextSeq++
	op := JournalOperation{
		Seq:       c.state.seq.nextSeq,
		Kind:      kind,
		Path:      path,
		Size:      size,
		Timestamp: time.Now(),
	}
	if srcPath != nil {
		cp := *srcPath
		op.SourcePath = &cp
	}
	if node != nil {
		op.NodeID = node.id
		op.Generation = node.gen
		op.EntryKind = node.kind
		op.Mode = node.mode
		if size == 0 {
			op.Size = node.size
		}
	}
	c.state.journal = append(c.state.journal, op)
	c.counters.journalEntries.Add(1)
	// A write changes bytes the backing file holds, not the namespace; resuming re-reads its size.
	if kind == JournalOpWrite {
		return
	}
	c.state.pendingOps = append(c.state.pendingOps, op)
	c.state.notePath(path)
	if srcPath != nil {
		c.state.notePath(*srcPath)
	}
	if node != nil {
		c.state.noteNode(node.id)
	}
}

// EnumerateChanges returns the O(changed nodes/paths) index without reading any lower directories.
func (c *Core) EnumerateChanges(logicalOnly bool) ([]ChangeEntry, error) {
	return c.EnumerateChangesReading(logicalOnly, func(string) bool { return true })
}

// EnumerateChangesReading is EnumerateChanges that reads only the files whose path in their root reads
// reports: writes wait meanwhile. A file with remembered content is never read. Any other file has no
// SHA256, and counts as changed once it was written.
func (c *Core) EnumerateChangesReading(logicalOnly bool, reads func(rel string) bool) ([]ChangeEntry, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	paths := collectTouchedPathsLocked(c)
	var result []ChangeEntry
	for _, qp := range paths {
		entry, include, err := buildChangeEntryLocked(c, qp, logicalOnly, reads(qp.Rel))
		if err != nil {
			return nil, err
		}
		if include {
			result = append(result, entry)
		}
	}
	return result, nil
}

func collectTouchedPathsLocked(c *Core) []QualifiedPath {
	touched := make(map[QualifiedPath]struct{})
	for qp := range c.state.pathIndex {
		touched[qp] = struct{}{}
	}
	for qp := range c.state.deletedPaths {
		touched[qp] = struct{}{}
	}
	paths := make([]QualifiedPath, 0, len(touched))
	for qp := range touched {
		paths = append(paths, qp)
	}
	sort.Slice(paths, func(i, j int) bool {
		if paths[i].RootID != paths[j].RootID {
			return paths[i].RootID < paths[j].RootID
		}
		return paths[i].Rel < paths[j].Rel
	})
	return paths
}

func buildChangeEntryLocked(c *Core, qp QualifiedPath, logicalOnly, read bool) (ChangeEntry, bool, error) {
	base := c.state.basesByPath[qp]
	if nid, ok := c.state.pathIndex[qp]; ok {
		node := c.state.nodesByID[nid]
		if node != nil && !node.flags.unlinked {
			if isContentlessPathLocked(c, qp, node) {
				if logicalOnly && base.Kind == EntryAbsent {
					return ChangeEntry{}, false, nil
				}
				return ChangeEntry{
					Path:              qp,
					Kind:              EntryAbsent,
					LogicalChange:     base.Kind != EntryAbsent,
					Deleted:           true,
					DirectoryReplaced: base.Kind == EntryDirectory,
					Base:              cloneBaseCapture(base),
				}, true, nil
			}
			isLogical, contentChanged, metaChanged, sha, err := evaluateNodeLogicalChangeLocked(c, qp, node, base, read)
			if err != nil {
				return ChangeEntry{}, false, err
			}
			if logicalOnly && !isLogical {
				return ChangeEntry{}, false, nil
			}
			var hlGroup string
			var hlPaths []QualifiedPath
			if len(node.paths) > 1 {
				hlGroup = fmt.Sprintf("node-%d-gen-%d", node.id, node.gen)
				for p := range node.paths {
					if _, hidden := c.state.transient[p]; !hidden {
						hlPaths = append(hlPaths, p)
					}
				}
				sort.Slice(hlPaths, func(i, j int) bool {
					if hlPaths[i].RootID != hlPaths[j].RootID {
						return hlPaths[i].RootID < hlPaths[j].RootID
					}
					return hlPaths[i].Rel < hlPaths[j].Rel
				})
			}
			var origin QualifiedPath
			if node.initial.originPath != nil && len(node.paths) == 1 {
				origin = *node.initial.originPath
			}
			return ChangeEntry{
				Origin:            origin,
				Path:              qp,
				NodeID:            node.id,
				Generation:        node.gen,
				Writes:            node.writes,
				Kind:              node.kind,
				PhysicalCopyUp:    node.flags.physicalCopyUp,
				LogicalChange:     isLogical,
				ContentChanged:    contentChanged,
				MetadataChanged:   metaChanged,
				DirectoryReplaced: ReplacesDirectory(base.Kind, node.kind),
				Final: ChangeFinalAttr{
					Mode:          node.mode,
					Size:          node.size,
					ModTime:       node.mtime,
					SHA256:        sha,
					LinkTarget:    node.flags.linkTarget,
					HardLinkGroup: hlGroup,
					HardLinkPaths: hlPaths,
					Xattrs:        cloneXattrs(workerXattrs(node.xattrs)),
				},
				Base: cloneBaseCapture(base),
			}, true, nil
		}
	}

	if del, isDel := c.state.deletedPaths[qp]; isDel {
		if base.Kind == EntryAbsent && logicalOnly {
			return ChangeEntry{}, false, nil
		}
		return ChangeEntry{
			Path:              qp,
			Kind:              EntryAbsent,
			LogicalChange:     base.Kind != EntryAbsent,
			Deleted:           true,
			DirectoryReplaced: del.ReplacedKind == EntryDirectory,
			Base:              cloneBaseCapture(base),
		}, true, nil
	}
	return ChangeEntry{}, false, nil
}

func evaluateNodeLogicalChangeLocked(
	c *Core,
	qp QualifiedPath,
	node *privateNode,
	base BaseCapture,
	read bool,
) (logical, contentChanged, metaChanged bool, sha string, err error) {
	if node.knownSHA != "" {
		sha, read = node.knownSHA, true
	} else if read && node.kind == EntryRegular && node.flags.backingName != "" {
		sha, err = hashWorkingFileLocked(c, qp, node.flags.backingName, node.flags.backingPath)
		if err != nil {
			return false, false, false, "", err
		}
	}
	newContent := node.flags.contentChanged
	if read {
		newContent = node.size != node.initial.size || sha != node.initial.sha256
	}
	if !node.flags.physicalCopyUp || base.Kind == EntryAbsent || base.Kind != node.kind {
		return true, true, node.flags.metadataChanged, sha, nil
	}
	if node.flags.namespaceAdded || len(node.paths) > 1 || (node.initial.originPath != nil && *node.initial.originPath != qp) {
		contentChanged = node.flags.contentChanged && newContent
		metaChanged = !metadataMatchesInitialLocked(node)
		return true, contentChanged, metaChanged, sha, nil
	}
	switch node.kind {
	case EntryRegular:
		contentChanged = newContent
	case EntrySymlink:
		contentChanged = node.flags.linkTarget != base.LinkTarget
	default:
		contentChanged = false
	}
	metaChanged = !metadataMatchesInitialLocked(node)
	logical = contentChanged || metaChanged
	return logical, contentChanged, metaChanged, sha, nil
}
