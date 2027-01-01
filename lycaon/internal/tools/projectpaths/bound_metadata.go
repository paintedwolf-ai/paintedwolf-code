package projectpaths

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// BoundDir holds a bound directory and its root descriptor open while listing
// and inspecting its immediate entries.
type BoundDir struct {
	dir           BoundPath
	root          *fseffect.ReadRoot
	ownsRoot      bool
	file          *os.File
	names         []string
	listed        bool
	includeHidden bool
	closed        bool
	listErr       error
}

// OpenDir admits and holds a directory without reading its membership.
func (p BoundPath) OpenDir() (*BoundDir, error) {
	return p.OpenDirWithRoot(nil)
}

// OpenDirWithRoot borrows shared when supplied; Close releases only owned roots.
func (p BoundPath) OpenDirWithRoot(shared *fseffect.ReadRoot) (*BoundDir, error) {
	if p.Null {
		return nil, invalidOperand(p.Resolved.DisplayPath, OperandNullDevice)
	}
	root := shared
	ownsRoot := false
	if root == nil {
		var err error
		root, err = p.openRoot()
		if err != nil {
			return nil, PathOperationError(p.Resolved.DisplayPath, err)
		}
		ownsRoot = true
	}
	closeRoot := func() {
		if ownsRoot {
			_ = root.Close()
		}
	}
	file, err := root.OpenExact(p.exactRelative)
	if err != nil {
		closeRoot()
		return nil, PathOperationError(p.Resolved.DisplayPath, err)
	}
	return bindOpenDirectory(p, root, ownsRoot, file)
}

// DirectoryEntriesLimitError reports membership beyond a consumer's bound.
type DirectoryEntriesLimitError struct{ Entries int }

func (e *DirectoryEntriesLimitError) Error() string {
	return "directory membership exceeds entry limit"
}

// DirectoryNames selects visible membership within a retained-name bound.
type DirectoryNames struct {
	Maximum       int
	IncludeHidden bool
	// Excluded names what the caller's own options pass over.
	Excluded func(name string) bool
}

func (o DirectoryNames) selects(name string) bool {
	return (o.IncludeHidden || !strings.HasPrefix(name, ".")) && (o.Excluded == nil || !o.Excluded(name))
}

// Names reads byte-ordered membership with one hidden-entry selection.
func (d *BoundDir) Names(options DirectoryNames) ([]string, error) {
	if d.listed {
		if err := d.AdmitDirectoryRead(); err != nil {
			return nil, err
		}
		if d.includeHidden != options.IncludeHidden {
			return nil, errors.New("directory membership selection changed")
		}
		if d.listErr == nil && options.Maximum > 0 && len(d.names) > options.Maximum {
			return nil, &DirectoryEntriesLimitError{Entries: options.Maximum + 1}
		}
		return d.names, d.listErr
	}
	d.listed, d.includeHidden = true, options.IncludeHidden
	var names []string
	for {
		if err := d.AdmitDirectoryRead(); err != nil {
			d.listErr = err
			return nil, err
		}
		batch, err := d.file.Readdirnames(1024)
		for _, name := range batch {
			// What stays out is reported, so only names the caller would show count.
			if options.selects(name) && d.VisibleChild(name) {
				names = append(names, name)
				if options.Maximum > 0 && len(names) > options.Maximum {
					d.listErr = &DirectoryEntriesLimitError{Entries: options.Maximum + 1}
					return nil, d.listErr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			d.listErr = PathOperationError(d.dir.Resolved.DisplayPath, err)
			return nil, d.listErr
		}
	}
	slices.Sort(names)
	d.names = names
	return d.names, nil
}

// Child admits an immediate name without reading its metadata or link target.
func (d *BoundDir) Child(name string) (BoundPath, error) {
	if d.closed {
		return BoundPath{}, os.ErrClosed
	}
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsRune(name, 0) {
		return BoundPath{}, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}
	child := d.dir.Child(name)
	if !d.VisibleChild(name) {
		return child, PathOperationError(child.Resolved.DisplayPath, fs.ErrNotExist)
	}
	if child.admitEntry != nil {
		dirName, err := d.currentPath()
		if err != nil {
			return child, PathOperationError(child.Resolved.DisplayPath, err)
		}
		actual := dirName + string(filepath.Separator) + name
		if strings.HasSuffix(dirName, string(filepath.Separator)) {
			actual = filepath.Join(dirName, name)
		}
		if err := child.admitEntry(actual); err != nil {
			return child, PathOperationError(child.Resolved.DisplayPath, err)
		}
	}
	return child, nil
}

// VisibleChild checks a listing before it can emit the name, even when
// it never descends. Content walks check after their own exclusions.
func (d *BoundDir) VisibleChild(name string) bool {
	if strings.Contains(d.dir.Resolved.Abs, settingsoverlay.DirName()) || name == settingsoverlay.DirName() || name == settingsoverlay.RecoveryDirName {
		child := d.dir.Resolved.Abs + string(filepath.Separator) + name
		if settingsoverlay.HasRecoverySegment(child) || settingsoverlay.IsRecoveryOnlyDir(child) {
			return false
		}
	}
	files := d.dir.leftOut
	return files == nil || !files.NamesOnly() || !files.Leave(filepath.Join(d.dir.Resolved.Abs, name))
}

// Close releases the held directory and root descriptors.
func (d *BoundDir) Close() error {
	d.closed = true
	if !d.ownsRoot {
		return d.file.Close()
	}
	return errors.Join(d.file.Close(), d.root.Close())
}

// StatChild binds and stats one immediate entry of the held directory without following links.
func (d *BoundDir) StatChild(name string) (BoundPath, fseffect.EntryStat, error) {
	child, err := d.BindChild(name)
	if err != nil {
		return child, fseffect.EntryStat{}, err
	}
	st, err := d.StatBoundChild(child, name)
	return child, st, err
}

// BindChild binds an immediate name without touching the filesystem, so a caller
// can consult the child's scope before paying for its metadata.
func (d *BoundDir) BindChild(name string) (BoundPath, error) {
	if d.closed {
		return BoundPath{}, os.ErrClosed
	}
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsRune(name, 0) {
		return BoundPath{}, &fs.PathError{Op: "openat", Path: name, Err: fs.ErrInvalid}
	}
	child := d.dir.Child(name)
	if !d.VisibleChild(name) {
		return child, PathOperationError(child.Resolved.DisplayPath, fs.ErrNotExist)
	}
	return child, nil
}

// StatBoundChild stats a child from BindChild without following links.
func (d *BoundDir) StatBoundChild(child BoundPath, name string) (fseffect.EntryStat, error) {
	st, err := d.root.StatChildAt(d.file, child.exactRelative, name, child.admitEntry)
	if err != nil {
		return fseffect.EntryStat{}, PathOperationError(child.Resolved.DisplayPath, err)
	}
	return st, nil
}

// StatChildFollowed resolves a symlink child's target through the held root.
func (d *BoundDir) StatChildFollowed(child BoundPath) (fseffect.EntryStat, error) {
	st, _, err := child.statAt(d.root, true, false)
	return st, err
}

// LookupChildFollowed distinguishes a dangling link from an unreadable target
// while retaining the directory walk's root.
func (d *BoundDir) LookupChildFollowed(child BoundPath) (fseffect.EntryStat, bool, error) {
	return child.statAt(d.root, true, true)
}

// Stat reads entry metadata through the held root without opening content.
// Without follow it reports the final entry itself, including a dangling or
// outward-pointing link; follow resolves contained links only.
func (p BoundPath) Stat(follow bool) (fseffect.EntryStat, error) {
	st, _, err := p.stat(follow, false)
	return st, err
}

// Lookup distinguishes a missing entry from a failed attempt to inspect it.
// Use the existing binding when a write destination has already been admitted.
func (p BoundPath) Lookup(follow bool) (fseffect.EntryStat, bool, error) {
	return p.stat(follow, true)
}

func (p BoundPath) stat(follow, lookup bool) (fseffect.EntryStat, bool, error) {
	if settingsoverlay.IsRecoveryRelPath(p.Resolved.ScopeRel) || settingsoverlay.HasRecoverySegment(p.Resolved.Abs) || settingsoverlay.IsRecoveryOnlyDir(p.Resolved.Abs) {
		if lookup {
			return fseffect.EntryStat{}, false, surveyPathEscapeReject(p.Resolved.DisplayPath)
		}
		return fseffect.EntryStat{}, false, PathOperationError(p.Resolved.DisplayPath, &fs.PathError{Op: "stat", Path: p.Resolved.DisplayPath, Err: fs.ErrNotExist})
	}
	root, err := p.openEntryRoot()
	if err != nil {
		return fseffect.EntryStat{}, false, PathOperationError(p.Resolved.DisplayPath, err)
	}
	defer func() { _ = root.Close() }()
	return p.statAt(root, follow, lookup)
}

func (p BoundPath) statAt(root *fseffect.ReadRoot, follow, lookup bool) (fseffect.EntryStat, bool, error) {
	admit := p.admitRead
	if !follow {
		admit = p.admitEntry
	}
	// Admission runs after the walk has found the entry. Its errors never
	// mean that a different path may be selected.
	reached := false
	if lookup && admit != nil {
		check := admit
		admit = func(actual string) error {
			reached = true
			return check(actual)
		}
	}
	st, err := root.Stat(p.exactRelative, follow, admit)
	if err != nil {
		if lookup && !reached && errors.Is(err, fs.ErrNotExist) {
			return fseffect.EntryStat{}, false, nil
		}
		return fseffect.EntryStat{}, false, PathOperationError(p.Resolved.DisplayPath, err)
	}
	return st, true, nil
}

// ReadDir lists a directory's entry names in unsigned byte order. The
// listing is the directory itself: no ignore rules, catalog or map apply.
func (p BoundPath) ReadDir() ([]string, error) {
	dir, err := p.OpenDir()
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.Names(DirectoryNames{IncludeHidden: true})
}

// LeavesOut reports, and records, a found file whose content or name stays out.
// A caller asks when it would read the file otherwise, so what its own options
// pass over is never reported. For a linked entry the file it points at counts too.
func (p BoundPath) LeavesOut(linked bool) bool {
	return p.leaves(p.Resolved.Abs) || linked && p.leaves(fspath.CanonicalPath(p.Resolved.Abs))
}

// leaves reports, and records, a found file that stays out of the result.
func (p BoundPath) leaves(path string) bool {
	return p.leftOut != nil && p.leftOut.Leave(path)
}

// StaysClosed reports, and records, a found folder whose entries stay out.
func (p BoundPath) StaysClosed() bool {
	return p.leftOut != nil && p.leftOut.Closes(fspath.CanonicalPath(p.Resolved.Abs))
}

// ReadDirFollowed is ReadDir for a caller that reads what the entries hold or
// point at: it passes over what excluded names and leaves out what stays out.
func (p BoundPath) ReadDirFollowed(excluded func(name string) bool) ([]string, error) {
	dir, err := p.OpenDir()
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Names(DirectoryNames{IncludeHidden: true, Excluded: excluded})
	if err != nil {
		return nil, err
	}
	kept := make([]string, 0, len(names))
	for _, name := range names {
		child, st, err := dir.StatChild(name)
		if err == nil && child.LeavesOut(st.Mode&fs.ModeSymlink != 0) {
			continue
		}
		// The caller meets any other fault when it reads the entry.
		kept = append(kept, name)
	}
	return kept, nil
}

// Child binds one entry beneath a bound directory with the same authority.
func (p BoundPath) Child(name string) BoundPath {
	child := p
	child.Resolved.Abs = p.Resolved.Abs + string(filepath.Separator) + name
	child.Resolved.ScopeRel = childScopeRel(p.Resolved.ScopeRel, child.Resolved.Abs, name)
	if filepath.Separator == '/' && p.exactRelative == p.Resolved.ScopeRel {
		child.exactRelative = child.Resolved.ScopeRel
	} else if p.exactRelative == "." || p.exactRelative == "" {
		child.exactRelative = name
	} else {
		child.exactRelative = p.exactRelative + string(filepath.Separator) + name
	}
	if p.Resolved.DisplayPath == p.Resolved.ScopeRel && name != "" && name != "." && name != ".." && filepath.Base(name) == name {
		child.Resolved.DisplayPath = child.Resolved.ScopeRel
	} else {
		child.Resolved.DisplayPath = filepath.ToSlash(filepath.Join(p.Resolved.DisplayPath, name))
	}
	return child
}

// childScopeRel shares the tail of the child's absolute path when it already spells
// the scope path, sparing a walk one allocation per entry.
func childScopeRel(parent, abs, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	if start := len(abs) - len(parent) - 1 - len(name); filepath.Separator == '/' && start > 0 && abs[start:start+len(parent)] == parent {
		return abs[start:]
	}
	return parent + "/" + name
}

// Readlink reads a link entry's target text, admitted at the entry itself, without
// authorizing or following the target.
func (p BoundPath) Readlink() (string, error) {
	root, err := p.openEntryRoot()
	if err != nil {
		return "", PathOperationError(p.Resolved.DisplayPath, err)
	}
	defer func() { _ = root.Close() }()
	target, err := root.Readlink(p.exactRelative, p.admitEntry)
	return target, PathOperationError(p.Resolved.DisplayPath, err)
}

// openEntryRoot distinguishes namespace metadata from the null byte stream.
func (p BoundPath) openEntryRoot() (*fseffect.ReadRoot, error) {
	if p.Null {
		return nil, invalidOperand(p.Resolved.DisplayPath, OperandNullDevice)
	}
	return p.openRoot()
}

// StatChildDestination checks a followed target and captures both addresses
// in the same contained operation. Scope is relative to the admitted root.
func (d *BoundDir) StatChildDestination(name string) (fseffect.EntryStat, string, string, error) {
	child, err := d.Child(name)
	if err != nil {
		return fseffect.EntryStat{}, "", "", err
	}
	var target, scope string
	st, err := d.root.Stat(child.exactRelative, true, func(actual string) error {
		if err := child.AdmitPathRead(actual); err != nil {
			return err
		}
		rel, err := entryScopeRel(child.Resolved.Root, "", actual)
		if err != nil {
			return err
		}
		target, scope = actual, rel
		return nil
	})
	if err != nil {
		return fseffect.EntryStat{}, "", "", PathOperationError(child.Resolved.DisplayPath, err)
	}
	return st, target, scope, nil
}
