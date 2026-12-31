package adapter

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// readLease lets a capture read entries whose mode shuts out their owner, so one of them does not
// keep the rest of a worker's changes from being saved. It gives every mode back when it closes. A
// record beside the stat manifest names each mode before it is lent, so when the engine dies in
// between, the next capture gives it back.
type readLease struct {
	record string
	roots  map[string]string
	file   *os.File
	// size is how much of the record is whole; anything behind it is a line cut short.
	size int64
	lent map[lentEntry]*lentMode
}

// lentEntry names one lent file or folder. The inode keeps its mode from going to a replacement.
type lentEntry struct {
	root, rel string
	inode     uint64
}

// lentMode is one changed mode. A later line for the same entry replaces an earlier one.
type lentMode struct {
	Root string      `json:"root"`
	Rel  string      `json:"rel"`
	Ino  uint64      `json:"ino"`
	Mode fs.FileMode `json:"mode"`
	Lent fs.FileMode `json:"lent"`
	// open is set once this lease has changed the mode, rather than read the record of another.
	open bool
}

func (m *lentMode) entry() lentEntry { return lentEntry{root: m.Root, rel: m.Rel, inode: m.Ino} }

// copyReads holds one lock per copy: two captures of it must not see each other's lent modes.
var copyReads sync.Map // map[string]*sync.Mutex

func lentModesPath(manifestPath string) string {
	return filepath.Join(filepath.Dir(manifestPath), enginepaths.WorkerLentModes.Name())
}

// lendReads claims a copy's tree for one capture and lets it open what it cannot read. The returned
// function ends both. An inspection leaves the tree's modes alone, so it refuses a tree that still
// has modes to get back.
func (s *statCapture) lendReads(roots []PreparedRoot) (func() error, error) {
	held, _ := copyReads.LoadOrStore(s.lentModes, new(sync.Mutex))
	lock := held.(*sync.Mutex)
	lock.Lock()
	lease := &readLease{record: s.lentModes, roots: make(map[string]string, len(roots))}
	for _, r := range roots {
		lease.roots[r.RootID] = r.WorkspacePath
	}
	left, size, err := readLentModes(s.lentModes)
	lease.lent, lease.size = left, size
	switch {
	case err != nil:
	case len(left) == 0:
	case s.readOnly:
		err = fmt.Errorf("copied tree has %d modes an interrupted capture lent", len(left))
	default:
		err = lease.close()
	}
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	if s.readOnly {
		return func() error { lock.Unlock(); return nil }, nil
	}
	s.reading = lease
	return func() error {
		defer lock.Unlock()
		s.reading = nil
		return lease.close()
	}, nil
}

// open makes one entry readable, once however often it is asked. info is its state before any change
// made here. A nil lease leaves the tree as it is.
func (l *readLease) open(qp layeredfs.QualifiedPath, info fs.FileInfo) error {
	need := fs.FileMode(0o400)
	if info.IsDir() {
		need = 0o500
	}
	perm := info.Mode().Perm()
	if l == nil || perm&need == need || !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}
	lent := &lentMode{Root: qp.RootID, Rel: qp.Rel, Ino: statIdentityOf(info).inode, Mode: perm, Lent: perm | need}
	held := l.lent[lent.entry()]
	switch {
	case held != nil && held.open:
		return nil
	case held != nil && held.Mode == lent.Mode:
		lent = held
	default:
		if err := l.note(lent); err != nil {
			return fmt.Errorf("record mode of %s: %w", qp.Rel, err)
		}
	}
	// The root keeps a name replaced by a link from reaching outside the tree.
	root, err := os.OpenRoot(l.roots[qp.RootID])
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Chmod(filepath.FromSlash(qp.Rel), lent.Lent); err != nil {
		return err
	}
	lent.open = true
	return nil
}

func (l *readLease) note(lent *lentMode) error {
	if l.file == nil {
		file, err := fseffect.OpenWrite(fseffect.PathLocation(l.record), true, 0o600)
		if err != nil {
			return err
		}
		if err := file.Truncate(l.size); err != nil {
			return errors.Join(err, file.Close())
		}
		l.file = file
	}
	if err := json.NewEncoder(l.file).Encode(lent); err != nil {
		return err
	}
	l.lent[lent.entry()] = lent
	return l.file.Sync()
}

// close gives the modes back, children before their folders. The record stays until all are back.
func (l *readLease) close() error {
	var errs []error
	for _, lent := range slices.Collect(maps.Values(l.lent)) {
		errs = append(errs, l.openAbove(lent))
	}
	if l.file != nil {
		errs = append(errs, l.file.Close())
		l.file = nil
	}
	childrenFirst := slices.SortedFunc(maps.Values(l.lent), func(a, b *lentMode) int { return strings.Compare(b.Rel, a.Rel) })
	for _, lent := range childrenFirst {
		errs = append(errs, lent.giveBack(l.roots[lent.Root]))
	}
	if err := errors.Join(errs...); err != nil || len(l.lent) == 0 {
		return err
	}
	clear(l.lent)
	l.size = 0
	if err := os.Remove(l.record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// openAbove opens the folders above a lent entry that are closed, by an interrupted close or since.
func (l *readLease) openAbove(lent *lentMode) error {
	root, err := os.OpenRoot(l.roots[lent.Root])
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for i, r := range lent.Rel {
		if r != '/' {
			continue
		}
		dir := lent.Rel[:i]
		info, err := root.Lstat(filepath.FromSlash(dir))
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			return nil
		}
		if err != nil {
			return err
		}
		if err := l.open(layeredfs.QualifiedPath{RootID: lent.Root, Rel: dir}, info); err != nil {
			return err
		}
	}
	return nil
}

// giveBack leaves an entry alone that was removed, replaced or given another mode.
func (m *lentMode) giveBack(workDir string) error {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	now, err := lstatWithoutLinks(root, m.Rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if statIdentityOf(now).inode != m.Ino || now.Mode().Perm() != m.Lent {
		return nil
	}
	return root.Chmod(filepath.FromSlash(m.Rel), m.Mode)
}

// readLentModes reads what an interrupted capture left and how long its whole lines are. A last line
// cut short names a mode that was never lent.
func readLentModes(record string) (map[lentEntry]*lentMode, int64, error) {
	out := make(map[lentEntry]*lentMode)
	file, err := os.Open(record)
	if errors.Is(err, fs.ErrNotExist) {
		return out, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	var size int64
	lines := bufio.NewReader(file)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, size, nil
			}
			return nil, 0, err
		}
		lent := new(lentMode)
		if err := json.Unmarshal(line, lent); err != nil {
			return nil, 0, fmt.Errorf("read lent modes: %w", err)
		}
		out[lent.entry()] = lent
		size += int64(len(line))
	}
}
