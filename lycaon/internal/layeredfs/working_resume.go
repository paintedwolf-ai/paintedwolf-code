package layeredfs

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrWorkingStateUnusable is working storage that cannot be resumed: its log is missing, from
// another format, or does not describe the files beside it. Recovery then starts from the view's
// last checkpoint.
var ErrWorkingStateUnusable = errors.New("layeredfs: working state cannot be resumed")

// ResumeReport says how much of a view's working state was restored.
type ResumeReport struct {
	FromSnapshot bool
	Records      int
	// TruncatedBytes is a torn or unreadable tail the replay stopped before. Every record before it
	// was applied.
	TruncatedBytes int64
}

// Resume reopens the view whose working storage is at cfg.BackingDir, as of the last complete
// record its log holds. It is for an engine that exited: the bytes and names it restores are what
// the kernel held, which a power loss does not keep.
func Resume(cfg Config) (*Core, ResumeReport, error) {
	c, err := newCore(cfg)
	if err != nil {
		return nil, ResumeReport{}, err
	}
	report, err := workingStorage{backing: c.backing, state: c.state, wal: c.wal}.load()
	if err != nil {
		c.roots.close()
		c.backing.close()
		return nil, report, errors.Join(ErrWorkingStateUnusable, err)
	}
	return c, report, nil
}

// workingStorage is the log and the files on disk that a view's state is read back from.
type workingStorage struct {
	backing *backingWorkspace
	state   *viewState
	wal     *workingLog
}

func (w workingStorage) load() (ResumeReport, error) {
	var report ResumeReport
	snapRaw, logRaw, err := w.backing.workingRecords()
	if err != nil {
		return report, err
	}
	report, err = w.replay(snapRaw, logRaw, nil)
	if err != nil {
		return report, err
	}
	if err := w.state.settleResumed(w.backing.workDir); err != nil {
		return report, err
	}
	if report.TruncatedBytes > 0 {
		// New records follow the last complete one, not the torn bytes after it.
		err := w.backing.withJournalDirFD(func(dirFD int, _ string) error {
			return truncateBackingFile(dirFD, workingLogName, w.wal.size)
		})
		if err != nil {
			return report, err
		}
	}
	return report, nil
}

func (b *backingWorkspace) workingRecords() ([]byte, []byte, error) {
	var snapRaw, logRaw []byte
	err := b.withJournalDirFD(func(dirFD int, _ string) error {
		var snapErr, logErr error
		snapRaw, snapErr = readAt(dirFD, workingSnapshotName)
		if errors.Is(snapErr, os.ErrNotExist) {
			snapErr = nil
		}
		logRaw, logErr = readAt(dirFD, workingLogName)
		return errors.Join(snapErr, logErr)
	})
	return snapRaw, logRaw, err
}

func (w workingStorage) replay(snapRaw, logRaw []byte, touched workingPaths) (ResumeReport, error) {
	var report ResumeReport
	var applied uint64
	var broken error
	if snapRaw != nil {
		var snap workingSnapshot
		if err := json.Unmarshal(snapRaw, &snap); err != nil {
			broken = err
		} else if snap.Format != workingStateFormat {
			broken = fmt.Errorf("snapshot format %d", snap.Format)
		} else {
			touched.add(snap.Paths, snap.Nodes)
			w.state.applyAlloc(snap.Alloc)
			w.state.applyPaths(snap.Paths, w.backing.baseDir)
			w.state.applyNodes(snap.Nodes)
			w.state.journal = append(w.state.journal, snap.Ops...)
			applied, report.FromSnapshot = snap.Seq, true
		}
	}
	valid, tail := int64(0), logRaw
	for len(tail) > 0 {
		rec, n, ok := decodeWorkingRecord(tail)
		if !ok {
			if hasTrailingValidRecord(tail) {
				return report, fmt.Errorf("damaged record at offset %d followed by valid record", valid)
			}
			break
		}
		if rec.Format != workingStateFormat {
			return report, fmt.Errorf("record format %d", rec.Format)
		}
		// After a gap the remaining names are still useful to recovery.
		// No state beyond it can be replayed.
		if rec.Seq > applied {
			touched.add(rec.Paths, rec.Nodes)
		}
		switch {
		case broken != nil || rec.Seq <= applied:
		case rec.Seq == applied+1:
			w.state.applyAlloc(rec.Alloc)
			w.state.applyPaths(rec.Paths, w.backing.baseDir)
			w.state.applyNodes(rec.Nodes)
			w.state.journal = append(w.state.journal, rec.Ops...)
			applied = rec.Seq
			report.Records++
		default:
			broken = fmt.Errorf("log skips from record %d to %d", applied, rec.Seq)
		}
		valid += int64(n)
		tail = tail[n:]
	}
	if broken != nil {
		return report, broken
	}
	report.TruncatedBytes = int64(len(logRaw)) - valid
	w.wal.seq, w.wal.size, w.wal.snapshotN = applied, valid, int64(len(snapRaw))
	return report, nil
}

// hasTrailingValidRecord reports whether a damaged frame in tail is followed by another complete
// framed record, meaning the damage is mid-log rather than a torn tail.
func hasTrailingValidRecord(tail []byte) bool {
	if len(tail) >= workingRecordHeader {
		size := int(binary.BigEndian.Uint32(tail[0:4]))
		if size > 0 && size <= len(tail)-workingRecordHeader {
			next := workingRecordHeader + size
			if next < len(tail) {
				if rec, _, ok := decodeWorkingRecord(tail[next:]); ok && rec.Seq > 0 {
					return true
				}
			}
		}
	}
	for off := 1; off+workingRecordHeader <= len(tail); off++ {
		if rec, _, ok := decodeWorkingRecord(tail[off:]); ok && rec.Seq > 0 {
			return true
		}
	}
	return false
}

func readAt(dirFD int, name string) ([]byte, error) {
	f, err := openBackingFileRO(dirFD, name, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrWorkingStateUnusable
	}
	return io.ReadAll(f)
}

// decodeWorkingRecord reads one framed record; ok is false for a torn or damaged frame.
func decodeWorkingRecord(raw []byte) (workingRecord, int, bool) {
	if len(raw) < workingRecordHeader {
		return workingRecord{}, 0, false
	}
	size := int(binary.BigEndian.Uint32(raw[0:4]))
	if size <= 0 || size > len(raw)-workingRecordHeader {
		return workingRecord{}, 0, false
	}
	payload := raw[workingRecordHeader : workingRecordHeader+size]
	if payload[0] != '{' {
		return workingRecord{}, 0, false
	}
	if crc32.Checksum(payload, workingLogCRC) != binary.BigEndian.Uint32(raw[4:8]) {
		return workingRecord{}, 0, false
	}
	var rec workingRecord
	if err := json.Unmarshal(payload, &rec); err != nil {
		return workingRecord{}, 0, false
	}
	return rec, workingRecordHeader + size, true
}

func (s *viewState) applyAlloc(a workingAlloc) {
	ids := &s.seq
	ids.nextNodeID, ids.nextGen = max(ids.nextNodeID, a.NodeID), max(ids.nextGen, a.Gen)
	ids.nextStorageID, ids.nextSeq = max(ids.nextStorageID, a.StorageID), max(ids.nextSeq, a.Seq)
}

// applyPaths takes each recorded path; a base file is named inside baseDir.
func (s *viewState) applyPaths(paths []workingPath, baseDir string) {
	for _, p := range paths {
		if p.Node != 0 {
			s.pathIndex[p.Path] = p.Node
		} else {
			delete(s.pathIndex, p.Path)
		}
		if p.Deleted != nil {
			s.deletedPaths[p.Path] = *p.Deleted
		} else {
			delete(s.deletedPaths, p.Path)
		}
		if p.Base != nil {
			base := cloneBaseCapture(*p.Base)
			if p.BaseFile != "" {
				base.BackingFile = filepath.Join(baseDir, filepath.Base(p.BaseFile))
			}
			s.basesByPath[p.Path] = base
		} else {
			delete(s.basesByPath, p.Path)
		}
	}
}

func (s *viewState) applyNodes(nodes []workingNode) {
	for _, r := range nodes {
		if r.Gone {
			delete(s.nodesByID, r.ID)
			continue
		}
		n := &privateNode{
			id: r.ID, origin: r.Origin, gen: r.Gen, kind: r.Kind, mode: r.Mode, size: r.Size,
			atime: r.ATime, mtime: r.MTime, ctime: r.CTime, xattrs: cloneXattrs(r.Xattrs),
			paths: make(map[QualifiedPath]struct{}, len(r.Paths)),
			initial: nodeInitialState{
				sha256: r.Initial.SHA256, size: r.Initial.Size, mode: r.Initial.Mode, mtime: r.Initial.MTime,
				xattrs: cloneXattrs(r.Initial.Xattrs), originPath: r.Initial.OriginPath,
			},
		}
		n.flags.unlinked, n.flags.physicalCopyUp = r.Unlinked, r.PhysicalCopyUp
		n.flags.contentChanged, n.flags.metadataChanged, n.flags.namespaceAdded = r.ContentChanged, r.MetadataChanged, r.NamespaceAdded
		n.flags.backingName, n.flags.gitHostPath, n.flags.linkTarget = r.BackingName, r.GitHostPath, r.LinkTarget
		n.flags.gitHostFile = r.GitHostFile
		for _, qpath := range r.Paths {
			n.paths[qpath] = struct{}{}
		}
		s.nodesByID[r.ID] = n
	}
}

// settleGitNames keeps those names of a file in a private repository that still reach it. The host
// changes such a name before the record of it is written, so an exit between the two leaves names in
// the log that are gone or already another file's. What lies on the host under a dropped name is read
// from there, like any file of the repository no command has touched.
func (s *viewState) settleGitNames(n *privateNode) {
	gitDir, repo := gitDirOfHostPath(n.flags.gitHostPath, n.paths)
	kept := ""
	for qpath := range n.paths {
		sub, isRepoRoot, ok := MatchRepoGitMetadataRel(qpath.Rel, repo)
		if gitDir != "" && ok && !isRepoRoot {
			host := filepath.Join(gitDir, filepath.FromSlash(sub))
			if file, known, err := hostFileAt(host); err == nil && (!known || n.flags.gitHostFile != nil && file == *n.flags.gitHostFile) {
				kept = host
				continue
			}
		}
		delete(n.paths, qpath)
		if s.pathIndex[qpath] == n.id {
			delete(s.pathIndex, qpath)
		}
		delete(s.deletedPaths, qpath)
		delete(s.basesByPath, qpath)
	}
	n.flags.gitHostPath, n.flags.gitHostFile = kept, nil
}

// gitDirOfHostPath finds the repository a host path lies in from the one of its names it belongs to.
func gitDirOfHostPath(host string, names map[QualifiedPath]struct{}) (gitDir, repo string) {
	slash := filepath.ToSlash(host)
	for qpath := range names {
		rel := "/" + cleanRelPath(qpath.Rel)
		at := strings.Index(rel, "/.git/")
		if at < 0 {
			continue
		}
		if dir, ok := strings.CutSuffix(slash, rel[at+len("/.git"):]); ok {
			return filepath.FromSlash(dir), strings.TrimPrefix(rel[:at], "/")
		}
	}
	return "", ""
}

// removeUnnamedBacking removes working files an exit left after the record that dropped their name.
func (s *viewState) removeUnnamedBacking(workDir string) error {
	named := make(map[string]bool, len(s.nodesByID))
	for _, n := range s.nodesByID {
		named[n.flags.backingName] = true
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !named[entry.Name()] {
			if err := os.Remove(filepath.Join(workDir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// settleResumed drops nodes only an open handle kept, checks that every name reaches a node
// whose bytes are present, and takes each written file's size and time from its backing file,
// since writes reach it without a record.
func (s *viewState) settleResumed(workDir string) error {
	for _, n := range s.nodesByID {
		if n.flags.gitHostPath != "" {
			s.settleGitNames(n)
		}
	}
	live := map[NodeID]bool{}
	for qpath, nid := range s.pathIndex {
		n := s.nodesByID[nid]
		if n == nil {
			return fmt.Errorf("%s names missing node %d", qpath.Rel, nid)
		}
		live[nid] = true
	}
	for nid, n := range s.nodesByID {
		if !live[nid] {
			// An engine exit can leave the bytes of an open, unlinked
			// file. Keep its record across compaction without restoring a name.
			if n.heldUnlink() {
				continue
			}
			delete(s.nodesByID, nid)
			continue
		}
		for qpath := range n.paths {
			if s.pathIndex[qpath] != nid {
				delete(n.paths, qpath)
			}
		}
		if n.origin != 0 {
			s.originIndex[n.origin] = nid
		}
		if n.kind != EntryRegular {
			continue
		}
		switch {
		case n.flags.gitHostPath != "":
			n.flags.backingPath = n.flags.gitHostPath
		case n.flags.backingName != "":
			n.flags.backingPath = filepath.Join(workDir, n.flags.backingName)
		default:
			return fmt.Errorf("file node %d has no backing", nid)
		}
		info, err := os.Lstat(n.flags.backingPath)
		if err != nil {
			return err
		}
		// Every recorded change sets ctime, so a backing file written later is newer than it.
		if info.Size() != n.size || info.ModTime().After(n.ctime) {
			n.size, n.mtime, n.ctime, n.flags.contentChanged = info.Size(), info.ModTime(), info.ModTime(), true
			n.mode &^= os.ModeSetuid | os.ModeSetgid
		}
		s.markDirtyBackingFile(n.flags.backingPath)
	}
	s.rebuildSpellings()
	return s.removeUnnamedBacking(workDir)
}
