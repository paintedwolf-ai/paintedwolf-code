package layeredfs

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
)

// A mounted view's state lives in memory, so working storage alone would lose the names its bytes
// sit under when the engine exits. Each mutation therefore appends one record to a log in the
// view's journal directory as it leaves: the current value of every path and node it touched, and
// the journal operations it added. Replaying the records over the last snapshot reproduces the
// state as of the last complete record. Nothing is flushed per record; an engine exit keeps what
// the kernel holds, and only a published checkpoint survives power loss.

const (
	workingLogName      = "working.log"
	workingSnapshotName = "working-state.json"
	// workingStateFormat versions the snapshot and every log record.
	workingStateFormat = 1
	// workingLogCompactBytes is the log size past which a mutation folds the log into a snapshot.
	workingLogCompactBytes = 4 << 20
	workingRecordHeader    = 8
)

var workingLogCRC = crc32.MakeTable(crc32.Castagnoli)

// workingLog is a view's append-only state log in its journal directory. mu guards the file and its
// sequence and is taken while Core.mu is held, so records reach the file in state order.
type workingLog struct {
	backing *backingWorkspace
	records *atomic.Int64

	mu        sync.Mutex
	file      *os.File
	seq       uint64
	size      int64
	snapshotN int64
	err       error
}

// notePath and noteNode record that a mutation changed qpath's entry or a node; Core.mu is held.
func (s *viewState) notePath(qpath QualifiedPath) {
	s.pendingPaths[qpath] = struct{}{}
	if nid, ok := s.pathIndex[qpath]; ok {
		s.pendingNodes[nid] = struct{}{}
	}
}

func (s *viewState) noteNode(nid NodeID) {
	if nid != 0 {
		s.pendingNodes[nid] = struct{}{}
	}
}

func (s *viewState) setBase(qpath QualifiedPath, base BaseCapture) {
	s.basesByPath[qpath] = base
	s.notePath(qpath)
}

func (s *viewState) dropBase(qpath QualifiedPath) {
	delete(s.basesByPath, qpath)
	s.notePath(qpath)
}

// workingRecord is one mutation's effect. Paths and nodes carry their values after it; a path with
// no node, deletion or base, and a node marked gone, no longer exist.
type workingRecord struct {
	Format int                `json:"format"`
	Seq    uint64             `json:"seq"`
	Alloc  workingAlloc       `json:"alloc"`
	Paths  []workingPath      `json:"paths,omitempty"`
	Nodes  []workingNode      `json:"nodes,omitempty"`
	Ops    []JournalOperation `json:"ops,omitempty"`
}

type workingAlloc struct {
	NodeID    uint64 `json:"node_id"`
	Gen       uint64 `json:"gen"`
	StorageID uint64 `json:"storage_id"`
	Seq       uint64 `json:"seq"`
}

type workingPath struct {
	Path     QualifiedPath `json:"path"`
	Node     NodeID        `json:"node,omitempty"`
	Deleted  *deletedState `json:"deleted,omitempty"`
	Base     *BaseCapture  `json:"base,omitempty"`
	BaseFile string        `json:"base_file,omitempty"`
}

type workingNode struct {
	ID              NodeID            `json:"id"`
	Gone            bool              `json:"gone,omitempty"`
	Origin          NodeID            `json:"origin,omitempty"`
	Gen             Generation        `json:"gen,omitempty"`
	Kind            EntryKind         `json:"kind,omitempty"`
	Mode            fs.FileMode       `json:"mode,omitempty"`
	Size            int64             `json:"size,omitempty"`
	ATime           time.Time         `json:"atime"`
	MTime           time.Time         `json:"mtime"`
	CTime           time.Time         `json:"ctime"`
	Xattrs          map[string][]byte `json:"xattrs,omitempty"`
	Paths           []QualifiedPath   `json:"paths,omitempty"`
	Unlinked        bool              `json:"unlinked,omitempty"`
	PhysicalCopyUp  bool              `json:"physical_copy_up,omitempty"`
	ContentChanged  bool              `json:"content_changed,omitempty"`
	MetadataChanged bool              `json:"metadata_changed,omitempty"`
	NamespaceAdded  bool              `json:"namespace_added,omitempty"`
	BackingName     string            `json:"backing_name,omitempty"`
	GitHostPath     string            `json:"git_host_path,omitempty"`
	// GitHostFile tells the file at GitHostPath from another one that took its name.
	GitHostFile *hostFile      `json:"git_host_file,omitempty"`
	LinkTarget  string         `json:"link_target,omitempty"`
	Initial     workingInitial `json:"initial"`
}

type hostFile struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// hostFileAt identifies what lies at path; known is false where the platform has no such identity.
func hostFileAt(path string) (file hostFile, known bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return hostFile{}, false, err
	}
	seen := fspath.ObserveFile(info)
	return hostFile{Device: seen.Identity.Device, Inode: seen.Identity.Inode}, seen.Known, nil
}

type workingInitial struct {
	SHA256     string            `json:"sha256,omitempty"`
	Size       int64             `json:"size,omitempty"`
	Mode       fs.FileMode       `json:"mode,omitempty"`
	MTime      time.Time         `json:"mtime"`
	Xattrs     map[string][]byte `json:"xattrs,omitempty"`
	OriginPath *QualifiedPath    `json:"origin_path,omitempty"`
}

// workingSnapshot is a view's whole state at log sequence Seq.
type workingSnapshot struct {
	Format int                `json:"format"`
	ViewID string             `json:"view_id"`
	Seq    uint64             `json:"seq"`
	Alloc  workingAlloc       `json:"alloc"`
	Paths  []workingPath      `json:"paths"`
	Nodes  []workingNode      `json:"nodes"`
	Ops    []JournalOperation `json:"ops"`
}

func (s *viewState) allocMarks() workingAlloc {
	a := s.seq
	return workingAlloc{NodeID: a.nextNodeID, Gen: a.nextGen, StorageID: a.nextStorageID, Seq: a.nextSeq}
}

func (s *viewState) pathRecord(qpath QualifiedPath) workingPath {
	rec := workingPath{Path: qpath, Node: s.pathIndex[qpath]}
	if state, ok := s.deletedPaths[qpath]; ok {
		rec.Deleted = &state
	}
	if base, ok := s.basesByPath[qpath]; ok {
		clone := cloneBaseCapture(base)
		rec.Base = &clone
		if base.BackingFile != "" {
			rec.BaseFile = filepath.Base(base.BackingFile)
		}
	}
	return rec
}

func (s *viewState) nodeRecord(nid NodeID) workingNode {
	n := s.nodesByID[nid]
	if n == nil {
		return workingNode{ID: nid, Gone: true}
	}
	rec := workingNode{
		ID: n.id, Origin: n.origin, Gen: n.gen, Kind: n.kind, Mode: n.mode, Size: n.size,
		ATime: n.atime, MTime: n.mtime, CTime: n.ctime, Xattrs: cloneXattrs(n.xattrs),
		Unlinked: n.flags.unlinked, PhysicalCopyUp: n.flags.physicalCopyUp, ContentChanged: n.flags.contentChanged,
		MetadataChanged: n.flags.metadataChanged, NamespaceAdded: n.flags.namespaceAdded,
		BackingName: n.flags.backingName, GitHostPath: n.flags.gitHostPath, LinkTarget: n.flags.linkTarget,
		Initial: workingInitial{
			SHA256: n.initial.sha256, Size: n.initial.size, Mode: n.initial.mode, MTime: n.initial.mtime,
			Xattrs: cloneXattrs(n.initial.xattrs), OriginPath: n.initial.originPath,
		},
	}
	if n.flags.gitHostPath != "" {
		if file, known, err := hostFileAt(n.flags.gitHostPath); err == nil && known {
			rec.GitHostFile = &file
		}
	}
	for qpath := range n.paths {
		rec.Paths = append(rec.Paths, qpath)
	}
	sortPaths(rec.Paths)
	return rec
}

func sortPaths(paths []QualifiedPath) {
	sort.Slice(paths, func(i, j int) bool {
		if paths[i].RootID != paths[j].RootID {
			return paths[i].RootID < paths[j].RootID
		}
		return paths[i].Rel < paths[j].Rel
	})
}

// endMutation appends the mutation's record, compacting the log once it is large, then lets a
// waiting barrier proceed.
func (c *Core) endMutation() {
	defer c.barrier.leaveMutation()
	c.mu.Lock()
	if c.state.released || (len(c.state.pendingPaths) == 0 && len(c.state.pendingNodes) == 0 && len(c.state.pendingOps) == 0) {
		c.mu.Unlock()
		return
	}
	rec := workingRecord{Format: workingStateFormat, Alloc: c.state.allocMarks(), Ops: c.state.pendingOps}
	for qpath := range c.state.pendingPaths {
		rec.Paths = append(rec.Paths, c.state.pathRecord(qpath))
	}
	for nid := range c.state.pendingNodes {
		rec.Nodes = append(rec.Nodes, c.state.nodeRecord(nid))
	}
	clear(c.state.pendingPaths)
	clear(c.state.pendingNodes)
	c.state.pendingOps = nil
	orphans, workDir, baseDir := c.state.orphans, c.backing.workDirFile, c.backing.baseDirFile
	c.state.orphans = nil
	defer removeOrphans(workDir, baseDir, orphans)
	compact := false
	c.wal.mu.Lock()
	if c.wal.err != nil {
		// Records after a lost one would replay over a gap, so the log stops for good.
		c.mu.Unlock()
		c.wal.mu.Unlock()
		return
	}
	if c.wal.size > workingLogCompactBytes && c.wal.size > 2*c.wal.snapshotN {
		compact = true
	}
	var snap workingSnapshot
	if compact {
		c.wal.seq++
		snap = c.state.snapshot(c.cfg.ViewID, c.wal.seq)
	}
	c.mu.Unlock()
	defer c.wal.mu.Unlock()
	if compact {
		if err := c.wal.writeSnapshot(snap); err != nil {
			c.wal.abandon(err)
		}
		return
	}
	c.wal.seq++
	rec.Seq = c.wal.seq
	if err := c.wal.appendRecord(rec); err != nil {
		c.wal.abandon(err)
	}
}

// orphanBacking hands a node's backing file over for removal; Core.mu is held.
func (s *viewState) orphanBacking(node *privateNode) {
	if node.flags.backingName != "" {
		s.orphans = append(s.orphans, backingOrphan{node: node, name: node.flags.backingName})
	}
}

// discardBase forgets a path's base and hands its copy over for removal; Core.mu is held.
func (s *viewState) discardBase(qpath QualifiedPath) {
	base, ok := s.basesByPath[qpath]
	if !ok {
		return
	}
	if base.BackingFile != "" {
		s.orphans = append(s.orphans, backingOrphan{name: filepath.Base(base.BackingFile)})
		delete(s.dirtyBackingFiles, base.BackingFile)
	}
	s.dropBase(qpath)
}

func removeOrphans(workDir, baseDir *os.File, orphans []backingOrphan) {
	for _, orphan := range orphans {
		if orphan.node == nil {
			_ = unlinkBackingFile(int(baseDir.Fd()), orphan.name)
			continue
		}
		orphan.node.flags.ioMu.Lock()
		_ = unlinkBackingFile(int(workDir.Fd()), orphan.name)
		orphan.node.flags.ioMu.Unlock()
	}
}

// abandon removes the log and snapshot after a failed append, so recovery finds no
// working state to resume rather than a state with a hole in it.
func (l *workingLog) abandon(cause error) {
	l.err = cause
	_ = l.backing.withJournalDirFD(func(dirFD int, _ string) error {
		return errors.Join(unlinkBackingFile(dirFD, workingLogName), unlinkBackingFile(dirFD, workingSnapshotName))
	})
}

// snapshot captures the whole state as log sequence seq; Core.mu is held.
func (s *viewState) snapshot(viewID string, seq uint64) workingSnapshot {
	snap := workingSnapshot{
		Format: workingStateFormat, ViewID: viewID, Seq: seq, Alloc: s.allocMarks(),
		Ops: append([]JournalOperation(nil), s.journal...),
	}
	paths := map[QualifiedPath]struct{}{}
	for qpath := range s.pathIndex {
		paths[qpath] = struct{}{}
	}
	for qpath := range s.deletedPaths {
		paths[qpath] = struct{}{}
	}
	for qpath := range s.basesByPath {
		paths[qpath] = struct{}{}
	}
	for qpath := range paths {
		snap.Paths = append(snap.Paths, s.pathRecord(qpath))
	}
	for nid := range s.nodesByID {
		snap.Nodes = append(snap.Nodes, s.nodeRecord(nid))
	}
	return snap
}

// ErrWorkingRecordTooLarge reports a serialized working-log record that cannot
// fit in the uint32 length prefix or platform-int frame buffer.
var ErrWorkingRecordTooLarge = errors.New("working log record exceeds frame limit")

func workingRecordFrameSize(payloadLen int64) (uint32, int, error) {
	maxPayload := min(int64(math.MaxUint32), int64(math.MaxInt-workingRecordHeader))
	if payloadLen < 0 || payloadLen > maxPayload {
		return 0, 0, fmt.Errorf("%w: payload length %d exceeds %d", ErrWorkingRecordTooLarge, payloadLen, maxPayload)
	}
	return uint32(payloadLen), int(payloadLen) + workingRecordHeader, nil
}

// appendRecord writes one framed record with a single write; the log's mutex is held.
func (l *workingLog) appendRecord(rec workingRecord) error {
	payload, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	payloadLen, frameLen, err := workingRecordFrameSize(int64(len(payload)))
	if err != nil {
		return err
	}
	file, err := l.openFile()
	if err != nil {
		return err
	}
	frame := make([]byte, frameLen)
	binary.BigEndian.PutUint32(frame[0:4], payloadLen)
	binary.BigEndian.PutUint32(frame[4:8], crc32.Checksum(payload, workingLogCRC))
	copy(frame[workingRecordHeader:], payload)
	n, err := file.Write(frame)
	l.size += int64(n)
	if err == nil {
		l.records.Add(1)
	}
	return err
}

// writeSnapshot replaces the snapshot, then empties the log the snapshot now covers. A crash
// between the two leaves records the replay skips by sequence.
func (l *workingLog) writeSnapshot(snap workingSnapshot) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	err = l.backing.withJournalDirFD(func(dirFD int, dirPath string) error {
		tmp := fmt.Sprintf("%s.%d.tmp", workingSnapshotName, l.backing.tmpSeq.Add(1))
		f, err := createExclusiveBackingFile(dirFD, tmp, filepath.Join(dirPath, tmp), 0o600)
		if err != nil {
			return err
		}
		_, wErr := f.Write(raw)
		if err := errors.Join(wErr, f.Close()); err != nil {
			_ = unlinkBackingFile(dirFD, tmp)
			return err
		}
		return renameBackingFile(dirFD, tmp, workingSnapshotName)
	})
	if err != nil {
		return err
	}
	file, err := l.openFile()
	if err != nil {
		return err
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	l.size, l.snapshotN = 0, int64(len(raw))
	return nil
}

// openFile opens the log for appending on first use and after the backing was parked.
func (l *workingLog) openFile() (*os.File, error) {
	if l.file != nil {
		return l.file, nil
	}
	var file *os.File
	err := l.backing.withJournalDirFD(func(dirFD int, dirPath string) error {
		var err error
		file, err = openAppendBackingFile(dirFD, workingLogName, filepath.Join(dirPath, workingLogName), 0o600)
		return err
	})
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err == nil {
		l.size = info.Size()
	}
	l.file = file
	return file, nil
}

// close closes the log file, as parking and release do.
func (l *workingLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// start begins an empty log, which marks the working storage as resumable from nothing.
func (l *workingLog) start() error {
	return l.backing.withJournalDirFD(func(dirFD int, _ string) error {
		if err := unlinkBackingFile(dirFD, workingSnapshotName); err != nil {
			return err
		}
		return resetBackingFile(dirFD, workingLogName, 0o600)
	})
}
