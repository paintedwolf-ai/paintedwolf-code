package search

import (
	"errors"
	"io/fs"
	"math"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// entry is one visited path: its spelling as printed, its held-root binding
// and its own (or, when followed, its target's) metadata.
type entry struct {
	display string
	name    string
	bound   projectpaths.BoundPath
	stat    fseffect.EntryStat
	depth   int
	start   string
	// Followed entries carry target metadata while retaining their path spelling.
	link, followed bool
	metadata       *entryMetadata
	parent         *projectpaths.BoundDir
	checkout       *gitrepo.CheckoutBinding
	catalog        *gitrepo.CatalogAddress
}

func (e entry) dir() bool  { return e.stat.Mode.IsDir() }
func (e entry) file() bool { return e.stat.Mode.IsRegular() }

// leavesOut reports, and records, a found entry whose content stays out. An
// operand was asked about by name.
func (e entry) leavesOut() bool { return e.depth > 0 && e.bound.LeavesOut(e.link || e.followed) }

// Every listed name charges traversal_visits before read filtering.
type walker struct {
	inv                   *invocation
	visited               int64
	logicalVisited        int64
	maximum               int64
	filters               map[string]sandbox.ReadFilter
	roots                 map[string]*fseffect.ReadRoot
	worktrees             *worktreeIdentityMemo
	lazy                  bool
	resumeAfter           traversalCursor
	resumeSiblingsCharged bool
	work                  discoveryWork
	held                  int64
}

func newWalker(inv *invocation) *walker {
	return &walker{
		inv:       inv,
		maximum:   inv.owners.limit("traversal_visits"),
		filters:   map[string]sandbox.ReadFilter{},
		roots:     map[string]*fseffect.ReadRoot{},
		worktrees: newWorktreeIdentityMemo(inv.tc),
	}
}

func (w *walker) close() {
	for _, r := range w.roots {
		w.work.opens += r.DescriptorOpens()
		peak, held := r.DirectoryIdentityDescriptors()
		w.work.identityPeak = max(w.work.identityPeak, peak)
		w.work.identityHeld += held
	}
	w.report()
	for k, r := range w.roots {
		_ = r.Close()
		delete(w.roots, k)
	}
}

func (w *walker) evictRoot(path string) {
	if old, ok := w.roots[path]; ok {
		w.work.opens += old.DescriptorOpens()
		peak, held := old.DirectoryIdentityDescriptors()
		w.work.identityPeak = max(w.work.identityPeak, peak)
		w.work.identityHeld += held
		_ = old.Close()
		delete(w.roots, path)
	}
}

func (w *walker) readRoot(bound projectpaths.BoundPath) *fseffect.ReadRoot {
	path := bound.Resolved.Root.Path
	if path == "" || bound.Resolved.External {
		return nil
	}
	if err := bound.Validate(); err != nil {
		w.evictRoot(path)
		return nil
	}
	if r, ok := w.roots[path]; ok {
		return r
	}
	r, err := fseffect.OpenReadRoot(path)
	if err != nil {
		return nil
	}
	w.work.roots++
	w.roots[path] = r
	return r
}

func (w *walker) readRootFor(e entry) *fseffect.ReadRoot {
	if !e.bound.Resolved.External {
		return w.readRoot(e.bound)
	}
	if e.catalog == nil || !e.catalog.Valid() {
		return nil
	}
	path := e.bound.Resolved.Root.Path
	if path == "" {
		return nil
	}
	if err := e.bound.AdmitPathRead(path); err != nil {
		w.evictRoot(path)
		return nil
	}
	if r, ok := w.roots[path]; ok {
		return r
	}
	r, err := e.bound.OpenSharedRoot()
	if err != nil {
		return nil
	}
	w.work.roots++
	w.roots[path] = r
	return r
}

func (w *walker) visit() error {
	w.visited++
	w.logicalVisited++
	if w.maximum > 0 && w.logicalVisited > w.maximum {
		return tools.CommandLimitExceeded("traversal_visits", w.maximum, w.logicalVisited)
	}
	return nil
}

// visitPhysical records a physically inspected candidate from an indexed plan
// whose logical traversal_visits budget is accounted for separately.
func (w *walker) visitPhysical() {
	w.visited++
}

// wouldExceedLogical reports whether charging n additional logical visits would
// exceed w.maximum without risking signed int64 overflow.
func (w *walker) wouldExceedLogical(n int64) bool {
	if w.maximum <= 0 || n <= 0 {
		return false
	}
	return w.logicalVisited >= w.maximum || n > w.maximum-w.logicalVisited
}

// chargeLogical accounts for logical traversal_visits consumed by an indexed
// subtree without inflating physical entry telemetry.
func (w *walker) chargeLogical(n int64) error {
	if n <= 0 {
		return nil
	}
	if w.maximum > 0 && w.wouldExceedLogical(n) {
		observed := int64(math.MaxInt64)
		if w.logicalVisited <= math.MaxInt64-n {
			observed = w.logicalVisited + n
		}
		w.logicalVisited = observed
		return tools.CommandLimitExceeded("traversal_visits", w.maximum, observed)
	}
	if w.logicalVisited > math.MaxInt64-n {
		w.logicalVisited = math.MaxInt64
	} else {
		w.logicalVisited += n
	}
	return nil
}

// operand binds one command-line path. follow reports the target of a final
// contained link instead of the link.
func (w *walker) operand(spelling string, follow bool) (entry, error) {
	if err := w.visit(); err != nil {
		return entry{}, err
	}
	var bound projectpaths.BoundPath
	var st fseffect.EntryStat
	var err error
	if !follow && w.inv.spec.Name == "find" {
		bound, st, err = w.inv.paths.BindEntry(w.inv.ctx, spelling)
	} else {
		bound, err = w.inv.paths.Bind(w.inv.ctx, spelling, false)
		if err == nil && !bound.Null {
			st, err = bound.Stat(false)
		}
	}
	if bound.Null {
		return entry{}, w.inv.usage(spelling, "a directory entry, not the null device")
	}
	if bound.Resolved.Root.Path != "" {
		w.work.metadata++
	}
	if err != nil {
		return entry{}, err
	}
	e := entry{display: spelling, name: baseName(spelling), bound: bound, stat: st, start: spelling, link: st.Mode&fs.ModeSymlink != 0}
	if e.link && follow {
		w.work.metadata++
		target, found, err := bound.Lookup(true)
		if err != nil {
			return entry{}, err
		}
		if found {
			e.stat, e.link, e.followed = target, false, true
		}
	}
	if !e.link && !e.followed {
		w.worktrees.bindOperand(&e)
	}
	return e, nil
}

const heldTraversalDirectories = 64

// openDirectory preserves parent-relative authority for reached directories.
func (w *walker) openDirectory(dir entry) (*projectpaths.BoundDir, error) {
	if dir.parent != nil {
		return dir.parent.OpenChildDirectory(dir.name)
	}
	return dir.bound.OpenDirWithRoot(w.readRootFor(dir))
}

// directoryNames observes membership without retaining it across command actions.
func (w *walker) directoryNames(dir entry) ([]string, error) {
	opened, err := w.openDirectory(dir)
	if err != nil {
		return nil, err
	}
	w.work.handles++
	w.work.peak = max(w.work.peak, w.held+1)
	defer func() { _ = opened.Close() }()
	return opened.Names(projectpaths.DirectoryNames{IncludeHidden: true})
}

// children keeps admitted, byte-ordered membership alive until the caller releases it.
func (w *walker) children(dir entry, follow bool) ([]entry, func(), error) {
	if dir.depth > 0 && dir.bound.StaysClosed() {
		return nil, func() {}, nil
	}
	opened, err := w.openDirectory(dir)
	if err != nil {
		return nil, func() {}, err
	}
	if !follow && !dir.followed {
		w.worktrees.enterDirectory(&dir)
	}
	w.work.handles++
	w.work.peak = max(w.work.peak, w.held+1)
	release := func() { _ = opened.Close() }
	retain := w.held < heldTraversalDirectories
	if retain {
		w.held++
		w.work.peak = max(w.work.peak, w.held)
		release = func() { w.held--; _ = opened.Close() }
	}
	lazy := w.lazy
	if !retain {
		w.lazy = false
	}
	entries, err := w.readChildren(dir, follow, opened)
	w.lazy = lazy
	if err != nil {
		release()
		return nil, func() {}, err
	}
	if !retain {
		release()
		for i := range entries {
			entries[i].parent = nil
		}
		return entries, func() {}, nil
	}
	for i := range entries {
		entries[i].parent = opened
	}
	return entries, release, nil
}

func (w *walker) readChildren(dir entry, follow bool, opened *projectpaths.BoundDir) ([]entry, error) {
	if entries, indexed, err := w.indexedChildren(dir, follow, opened); indexed || err != nil {
		return entries, err
	}

	maximum := 0
	if w.maximum > 0 && w.resumeAfter.empty() {
		maximum = int(max(1, w.maximum-w.logicalVisited))
	}
	names, err := opened.Names(projectpaths.DirectoryNames{Maximum: maximum, IncludeHidden: true})
	if err != nil {
		var exceeded *projectpaths.DirectoryEntriesLimitError
		if errors.As(err, &exceeded) {
			w.logicalVisited = w.maximum
			return nil, w.visit()
		}
		return nil, err
	}
	w.work.listed++
	filter, err := w.filter(dir.bound)
	if err != nil {
		return nil, err
	}
	dirRel := normalizeCatalogRel(dir.bound.Resolved.ScopeRel)
	out := make([]entry, 0, len(names))
	for _, name := range names {
		if err := w.inv.ctx.Err(); err != nil {
			return nil, err
		}
		if !w.resumeAfter.empty() {
			childRel := joinCatalogRel(dirRel, name)
			if w.resumeAfter.alreadyVisited(childRel) {
				if !w.resumeAfter.shouldDescend(childRel) {
					continue
				}
			} else if !w.resumeSiblingsCharged {
				if err := w.visit(); err != nil {
					return nil, err
				}
			}
		} else if err := w.visit(); err != nil {
			return nil, err
		}
		child, err := opened.BindChild(name)
		if err != nil {
			if _, ok := projectpaths.UtilityFailure(w.inv.tc.Effects.Out, joinDisplay(dir.display, name), err); ok {
				continue
			}
			return nil, err
		}
		if !entryMayBeRead(filter, child.Resolved.ScopeRel) {
			continue
		}
		w.work.metadata++
		w.work.relative++
		st, err := opened.StatBoundChild(child, name)
		if err != nil {
			if _, ok := projectpaths.UtilityFailure(w.inv.tc.Effects.Out, joinDisplay(dir.display, name), err); ok {
				continue // removed between listing and inspection
			}
			return nil, err
		}
		display := child.Resolved.DisplayPath
		if dir.display == "." || dir.display != dir.bound.Resolved.DisplayPath {
			display = joinDisplay(dir.display, name)
		}
		e := entry{display: display, name: name, bound: child, stat: st, depth: dir.depth + 1, start: dir.start, link: st.Mode&fs.ModeSymlink != 0}
		if e.link && follow {
			w.work.metadata++
			target, found, err := opened.LookupChildFollowed(child)
			if err != nil {
				if reason, ok := projectpaths.UtilityFailure(w.inv.tc.Effects.Out, display, err); ok {
					w.inv.fail(false, "'%s': %s", display, reason)
					continue
				}
				return nil, err
			}
			if found {
				e.stat, e.link, e.followed = target, false, true
			}
		}
		if !e.link && !e.followed {
			inheritChildCatalog(dir, &e)
		}
		if filter != nil && !filter(child.Resolved.ScopeRel, e.dir()) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// filter is the read boundary's protected-path predicate for a root.
func (w *walker) filter(bound projectpaths.BoundPath) (sandbox.ReadFilter, error) {
	root := bound.Resolved.Root.Path
	boundary := w.inv.owners.Revisions.Boundary
	if root == "" || bound.Resolved.External || boundary == nil {
		return nil, nil
	}
	if f, ok := w.filters[root]; ok {
		return f, nil
	}
	scope, err := boundary.CompileReadScope(w.inv.ctx, root, w.inv.tc.ProfileID())
	if err != nil {
		return nil, err
	}
	profile := scope.Profile
	if leftOut := sandbox.LeftOutFilesFrom(w.inv.ctx); leftOut != nil {
		base := profile
		profile = func(rel string, isDir bool) bool {
			if base != nil && !base(rel, isDir) {
				return false
			}
			return !leftOut.Leave(filepath.Join(root, filepath.FromSlash(rel)))
		}
	}
	w.filters[root] = profile
	return profile, nil
}

// identity names a followed directory for cycle detection.
func identity(st fseffect.EntryStat) ([2]uint64, bool) {
	return [2]uint64{st.Device, st.Inode}, st.POSIX
}

func joinDisplay(dir, name string) string {
	switch {
	case dir == "":
		return name
	case strings.HasSuffix(dir, "/"):
		return dir + name
	}
	return dir + "/" + name
}

func baseName(spelling string) string {
	trimmed := strings.TrimRight(spelling, "/")
	if trimmed == "" {
		return spelling
	}
	if i := strings.LastIndexByte(trimmed, '/'); i >= 0 {
		return trimmed[i+1:]
	}
	return trimmed
}
