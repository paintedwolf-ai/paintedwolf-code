package adapter

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	lent   []lentMode
}

// lentMode is one changed mode. The inode keeps it from being given to a replacement.
type lentMode struct {
	Root string      `json:"root"`
	Rel  string      `json:"rel"`
	Ino  uint64      `json:"ino"`
	Mode fs.FileMode `json:"mode"`
	Lent fs.FileMode `json:"lent"`
}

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
	left, err := readLentModes(s.lentModes)
	switch {
	case err != nil:
	case len(left) == 0:
	case s.readOnly:
		err = fmt.Errorf("copied tree has %d modes an interrupted capture lent", len(left))
	default:
		lease.lent = left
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

// open makes one entry readable. info is its state before any change made here. A nil lease leaves
// the tree as it is.
func (l *readLease) open(qp layeredfs.QualifiedPath, info fs.FileInfo) error {
	need := fs.FileMode(0o400)
	if info.IsDir() {
		need = 0o500
	}
	perm := info.Mode().Perm()
	if l == nil || perm&need == need || !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}
	lent := lentMode{Root: qp.RootID, Rel: qp.Rel, Ino: statIdentityOf(info).inode, Mode: perm, Lent: perm | need}
	if err := l.note(lent); err != nil {
		return fmt.Errorf("record mode of %s: %w", qp.Rel, err)
	}
	// The root keeps a name replaced by a link from reaching outside the tree.
	root, err := os.OpenRoot(l.roots[qp.RootID])
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.Chmod(filepath.FromSlash(qp.Rel), lent.Lent)
}

func (l *readLease) note(lent lentMode) error {
	if l.file == nil {
		file, err := fseffect.OpenWrite(fseffect.PathLocation(l.record), true, 0o600)
		if err != nil {
			return err
		}
		l.file = file
	}
	if err := json.NewEncoder(l.file).Encode(lent); err != nil {
		return err
	}
	l.lent = append(l.lent, lent)
	return l.file.Sync()
}

// close gives the modes back, children before their folders. The record stays until all are back.
func (l *readLease) close() error {
	var errs []error
	if l.file != nil {
		errs = append(errs, l.file.Close())
		l.file = nil
	}
	for _, lent := range slices.Backward(l.lent) {
		errs = append(errs, lent.giveBack(l.roots[lent.Root]))
	}
	if err := errors.Join(errs...); err != nil || len(l.lent) == 0 {
		return err
	}
	l.lent = nil
	if err := os.Remove(l.record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// giveBack leaves an entry alone that was removed, replaced or given another mode. A folder above it
// that is closed again already got its mode back, and this entry did before it.
func (m lentMode) giveBack(workDir string) error {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	now, err := lstatWithoutLinks(root, m.Rel)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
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

// readLentModes reads what an interrupted capture left. A last line cut short names a mode that was
// never lent.
func readLentModes(record string) ([]lentMode, error) {
	file, err := os.Open(record)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	var out []lentMode
	lines := bufio.NewReader(file)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		var lent lentMode
		if err := json.Unmarshal(line, &lent); err != nil {
			return nil, fmt.Errorf("read lent modes: %w", err)
		}
		out = append(out, lent)
	}
}
