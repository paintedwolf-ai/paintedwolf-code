package layeredfs

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type osFileReadHandle struct {
	file *os.File
}

func (h *osFileReadHandle) Read(p []byte) (int, error) {
	return h.file.Read(p)
}

func (h *osFileReadHandle) ReadAt(p []byte, off int64) (int, error) {
	return h.file.ReadAt(p, off)
}

func (h *osFileReadHandle) Seek(offset int64, whence int) (int64, error) {
	return h.file.Seek(offset, whence)
}

func (h *osFileReadHandle) Stat() (os.FileInfo, error) {
	return h.file.Stat()
}

func (h *osFileReadHandle) Close() error {
	if h == nil || h.file == nil {
		return nil
	}
	return h.file.Close()
}

// MemoryParentLayer is an in-memory and backing-file ParentLayer implementation
// for retained parent checkpoints.
type MemoryParentLayer struct {
	mu      sync.RWMutex
	entries map[QualifiedPath]ParentEntry
}

// NewMemoryParentLayer creates an empty retained parent layer.
func NewMemoryParentLayer() *MemoryParentLayer {
	return &MemoryParentLayer{
		entries: make(map[QualifiedPath]ParentEntry),
	}
}

// SetEntry records or updates an entry in the parent layer.
func (l *MemoryParentLayer) SetEntry(qpath QualifiedPath, entry ParentEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	qpath.Rel = cleanRelPath(qpath.Rel)
	if len(entry.Xattrs) > 0 {
		cp := make(map[string][]byte, len(entry.Xattrs))
		for k, v := range entry.Xattrs {
			cp[k] = append([]byte(nil), v...)
		}
		entry.Xattrs = cp
	}
	l.entries[qpath] = entry
}

// Lookup resolves a qualified path in the parent checkpoint layer.
func (l *MemoryParentLayer) Lookup(qpath QualifiedPath) (ParentEntry, bool, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	qpath.Rel = cleanRelPath(qpath.Rel)
	entry, ok := l.entries[qpath]
	if !ok {
		return ParentEntry{}, false, nil
	}
	return cloneParentEntry(entry), true, nil
}

// OpenContent opens the immutable backing file for a regular file in the parent checkpoint.
func (l *MemoryParentLayer) OpenContent(qpath QualifiedPath) (*osFileReadHandle, error) {
	l.mu.RLock()
	qpath.Rel = cleanRelPath(qpath.Rel)
	entry, ok := l.entries[qpath]
	l.mu.RUnlock()
	if !ok || entry.Kind != EntryRegular {
		return nil, os.ErrNotExist
	}
	if entry.BackingAbs == "" {
		return nil, fmt.Errorf("parent layer missing backing file for %v", qpath)
	}
	f, err := os.Open(entry.BackingAbs)
	if err != nil {
		return nil, err
	}
	return &osFileReadHandle{file: f}, nil
}

// ListDir returns the immediate child entries recorded under dir in this parent layer.
func (l *MemoryParentLayer) ListDir(dir QualifiedPath) (map[string]ParentEntry, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	dirRel := cleanRelPath(dir.Rel)
	prefix := ""
	if dirRel != "." {
		prefix = dirRel + "/"
	}
	out := make(map[string]ParentEntry)
	for qp, entry := range l.entries {
		if qp.RootID != dir.RootID {
			continue
		}
		if qp.Rel == "." || qp.Rel == dirRel {
			continue
		}
		var rest string
		if prefix == "" {
			rest = qp.Rel
		} else {
			if !strings.HasPrefix(qp.Rel, prefix) {
				continue
			}
			rest = strings.TrimPrefix(qp.Rel, prefix)
		}
		if rest == "" || strings.Contains(rest, "/") {
			continue
		}
		out[rest] = cloneParentEntry(entry)
	}
	return out, nil
}

// LookupParents returns what a chain of parent checkpoints, given newest first, has at qpath, and the
// layer that has it. The newest checkpoint that made or removed the name decides, or that removed or
// replaced a folder above it. A checkpoint may record a child without its new folder, so a folder
// known only from its child stands against an older removal or file. Only while the result is still
// Synthetic may the project have the folder too, with its real mode and attributes.
func LookupParents(layers []ParentLayer, qpath QualifiedPath) (ParentEntry, ParentLayer, bool, error) {
	qpath.Rel = cleanRelPath(qpath.Rel)
	above := QualifiedPath{RootID: qpath.RootID, Rel: path.Dir(qpath.Rel)}
	var implied ParentEntry
	var impliedBy ParentLayer
	for _, layer := range layers {
		entry, ok, err := layer.Lookup(qpath)
		if err != nil {
			return ParentEntry{}, nil, false, err
		}
		if entry.Synthetic && impliedBy == nil {
			implied, impliedBy = entry, layer
		}
		if !ok || entry.Synthetic {
			closed, err := closesFolder(layer, above)
			if err != nil {
				return ParentEntry{}, nil, false, err
			}
			if !closed {
				continue
			}
			entry = ParentEntry{Kind: EntryAbsent}
		}
		if impliedBy != nil && entry.Kind != EntryDirectory {
			implied.Synthetic = false
			return implied, impliedBy, true, nil
		}
		return entry, layer, true, nil
	}
	return implied, impliedBy, impliedBy != nil, nil
}

// closesFolder reports whether layer removed or replaced dir or a folder above it, so that nothing
// older is left below. What layer itself has there stays.
func closesFolder(layer ParentLayer, dir QualifiedPath) (bool, error) {
	for rel := cleanRelPath(dir.Rel); rel != "."; rel = path.Dir(rel) {
		entry, ok, err := layer.Lookup(QualifiedPath{RootID: dir.RootID, Rel: rel})
		if err != nil || ok && (entry.Kind != EntryDirectory || entry.Replaced) {
			return err == nil, err
		}
	}
	return false, nil
}

type parentLayerSnapshotter interface {
	EntriesForRoot(rootID string) map[string]ParentEntry
}

// EntriesForRoot returns a snapshot of all non-root entries recorded for rootID in this parent layer.
func (l *MemoryParentLayer) EntriesForRoot(rootID string) map[string]ParentEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make(map[string]ParentEntry)
	for qp, entry := range l.entries {
		if qp.RootID == rootID && qp.Rel != "." && qp.Rel != "" {
			out[qp.Rel] = cloneParentEntry(entry)
		}
	}
	return out
}

func cloneParentEntry(e ParentEntry) ParentEntry {
	if len(e.Xattrs) > 0 {
		cp := make(map[string][]byte, len(e.Xattrs))
		for k, v := range e.Xattrs {
			cp[k] = append([]byte(nil), v...)
		}
		e.Xattrs = cp
	}
	return e
}

func cleanRelPath(rel string) string {
	rel = filepath.ToSlash(filepath.Clean(rel))
	rel = strings.TrimPrefix(rel, "./")
	if rel == "" || rel == "/" {
		return "."
	}
	return rel
}

func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// RegisterLowerProvider registers a custom or virtual LowerProvider for a RootID.
func (c *Core) RegisterLowerProvider(rootID string, provider LowerProvider) error {
	if err := c.barrier.enterMutation(); err != nil {
		return err
	}
	defer c.endMutation()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.released {
		return ErrViewReleased
	}
	if _, ok := c.roots.byID[rootID]; !ok {
		return ErrInvalidRoot
	}
	c.roots.providers[rootID] = provider
	return nil
}

// ViewID returns the unique view identifier.
func (c *Core) ViewID() string {
	return c.cfg.ViewID
}

// Stats returns a snapshot of the deterministic operation and byte counters.
func (c *Core) Stats() Stats {
	c.mu.RLock()
	logical := countLogicalChangesLocked(c)
	c.mu.RUnlock()
	return Stats{
		LowerDirReads:     c.counters.lowerDirReads.Load(),
		LowerLookups:      c.counters.lowerLookups.Load(),
		LowerContentReads: c.counters.lowerContentReads.Load(),
		PhysicalCopyUps:   c.counters.physicalCopyUps.Load(),
		LogicalChanges:    int64(logical),
		CapturedBaseBytes: c.counters.capturedBaseBytes.Load(),
		JournalEntries:    c.counters.journalEntries.Load(),
		Flushes:           c.counters.flushes.Load(),
		BarrierExpiries:   c.counters.barrierExpiries.Load(),
		WorkingLogRecords: c.counters.workingLogRecords.Load(),
	}
}

// ResetStepStats clears per-scenario lower read/lookup counters while preserving view state.
func (c *Core) ResetStepStats() {
	c.counters.lowerDirReads.Store(0)
	c.counters.lowerLookups.Store(0)
}

func ensurePrivateDirNodeLocked(c *Core, qpath QualifiedPath, attr EntryAttr) *privateNode {
	if nid, ok := c.state.pathIndex[qpath]; ok {
		if n := c.state.nodesByID[nid]; n != nil && !n.flags.unlinked {
			return n
		}
	}
	var gitHost string
	if hostPath, isRepoRoot, ok, _ := resolveMutableGitTarget(c, qpath); ok && !isRepoRoot {
		gitHost = hostPath
	}
	nid, gen := c.state.allocNodeID()
	node := &privateNode{
		id:     nid,
		gen:    gen,
		kind:   EntryDirectory,
		mode:   attr.Mode,
		atime:  attr.ATime,
		mtime:  attr.ModTime,
		ctime:  attr.CTime,
		xattrs: cloneXattrs(attr.Xattrs),
		paths:  map[QualifiedPath]struct{}{qpath: {}},
		flags: nodeFlags{
			gitHostPath: gitHost,
		},
	}
	c.state.nodesByID[nid] = node
	c.state.noteNode(nid)
	c.state.setPrivatePath(qpath, nid)
	if attr.Layer != LayerPrivate {
		node.flags.physicalCopyUp = true
		node.initial = nodeInitialState{mode: attr.Mode, mtime: attr.ModTime, xattrs: cloneXattrs(attr.Xattrs), originPath: &qpath}
		recordOriginLocked(c, node, attr.NodeID)
	}
	return node
}

func ensureCopiedUpNode(c *Core, qpath QualifiedPath, expectedGen uint64) (*privateNode, error) {
	res, err := lookupExactComponent(c, qpath)
	if err != nil {
		return nil, err
	}
	base, err := ensureBaseCaptured(c, qpath)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.released {
		return nil, ErrViewReleased
	}
	if c.state.nsGen != expectedGen {
		return nil, errNamespaceRetry
	}
	if nid, ok := c.state.pathIndex[qpath]; ok {
		if n := c.state.nodesByID[nid]; n != nil && !n.flags.unlinked {
			if refreshMutableGitNodeLocked(c, qpath, n) {
				return n, nil
			}
		}
	}
	switch res.attr.Kind {
	case EntryRegular:
		return ensureWritableNodeLocked(c, qpath, base, OpenWriteOnly, res.attr.Mode, expectedGen)
	case EntryDirectory:
		return ensurePrivateDirNodeLocked(c, qpath, res.attr), nil
	case EntrySymlink:
		var gitHost string
		if hostPath, isRepoRoot, ok, _ := resolveMutableGitTarget(c, qpath); ok && !isRepoRoot {
			gitHost = hostPath
		}
		nid, gen := c.state.allocNodeID()
		originCopy := qpath
		node := &privateNode{
			id:     nid,
			gen:    gen,
			kind:   EntrySymlink,
			mode:   res.attr.Mode,
			size:   int64(len(res.attr.LinkTarget)),
			atime:  res.attr.ATime,
			mtime:  res.attr.ModTime,
			ctime:  res.attr.CTime,
			xattrs: cloneXattrs(res.attr.Xattrs),
			paths:  map[QualifiedPath]struct{}{qpath: {}},
			flags: nodeFlags{
				physicalCopyUp: true,
				gitHostPath:    gitHost,
				linkTarget:     res.attr.LinkTarget,
			},
			initial: nodeInitialState{
				mode:       res.attr.Mode,
				mtime:      res.attr.ModTime,
				xattrs:     cloneXattrs(res.attr.Xattrs),
				originPath: &originCopy,
			},
		}
		c.state.nodesByID[nid] = node
		c.state.noteNode(nid)
		c.state.setPrivatePath(qpath, nid)
		recordOriginLocked(c, node, res.attr.NodeID)
		c.counters.physicalCopyUps.Add(1)
		return node, nil
	default:
		return nil, fmt.Errorf("unsupported entry kind %s", res.attr.Kind)
	}
}
