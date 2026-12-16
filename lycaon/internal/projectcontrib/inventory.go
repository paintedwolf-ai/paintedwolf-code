package projectcontrib

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/pathfold"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

const inventoryRoots = 16
const inventoryPaths = 512
const inventoryBytes = 16 << 20

type inventoryRoot struct {
	index     []governance.ResolvedAgentsMD
	dirty     map[string]struct{}
	full      bool
	ready     bool
	gen       uint64
	validated time.Time
	touched   time.Time
	flight    *inventoryFlight
	denied    *projectroot.CoverageDenied
}

type inventoryFlight struct {
	done   chan struct{}
	full   bool
	gen    uint64
	cancel context.CancelFunc
	index  []governance.ResolvedAgentsMD
	err    error
	// superseded is set when a later change replaced this flight; joined
	// readers then join the replacement instead of taking this result.
	superseded bool
}

// Inventory caches discovery paths and captures fresh file bytes on each scan.
type Inventory struct {
	mu        sync.Mutex
	roots     map[string]*inventoryRoot
	stop      func()
	ctx       context.Context
	cancel    context.CancelFunc
	refreshes sync.WaitGroup
	slots     chan struct{}
	walk      func(context.Context, string) ([]governance.ResolvedAgentsMD, error)
	coverage  func(string) repochange.WatchCoverage
}

func NewInventory() *Inventory {
	i := &Inventory{roots: make(map[string]*inventoryRoot), slots: make(chan struct{}, 2), walk: governance.ListIndex, coverage: repochange.Coverage}
	i.ctx, i.cancel = context.WithCancel(context.Background())
	i.stop = repochange.RegisterObserver(i.changed)
	return i
}

// Close stops admission and waits for active discovery to return.
func (i *Inventory) Close() {
	i.mu.Lock()
	i.cancel()
	i.mu.Unlock()
	i.stop()
	i.refreshes.Wait()
}

// Scan joins a shared directory index with the current contributed bytes.
func (i *Inventory) Scan(ctx context.Context, roots []string) (Manifest, error) {
	return i.scan(ctx, roots, 0)
}

// ScanRecent reuses an index validated within maxAge even if changes marked it dirty.
// Status reads use it; reads that record or act on the inventory use Scan.
func (i *Inventory) ScanRecent(ctx context.Context, roots []string, maxAge time.Duration) (Manifest, error) {
	return i.scan(ctx, roots, maxAge)
}

// SetWalk overrides the recursive AGENTS.md directory walker.
func (i *Inventory) SetWalk(fn func(context.Context, string) ([]governance.ResolvedAgentsMD, error)) {
	if i == nil || fn == nil {
		return
	}
	i.mu.Lock()
	i.walk = fn
	i.mu.Unlock()
}

// PublishedSnapshot consumes already-published discovery indices without
// blocking on or joining an in-flight recursive walk. Missing or stale roots
// trigger background refresh and report ready=false when unpublished.
func (i *Inventory) PublishedSnapshot(ctx context.Context, roots []string) (Manifest, bool, error) {
	if err := i.ctx.Err(); err != nil {
		return Manifest{}, false, err
	}
	roots = cleanRoots(roots)
	indices := make(map[string][]governance.ResolvedAgentsMD, len(roots))
	allReady := true
	for _, root := range roots {
		index, ready, err := i.peekOrSchedule(ctx, root)
		if err != nil {
			return Manifest{}, false, err
		}
		if !ready {
			allReady = false
			continue
		}
		indices[root] = index
	}
	if !allReady {
		return Manifest{}, false, nil
	}
	manifest, err := i.buildManifest(ctx, roots, indices)
	if err != nil {
		return Manifest{}, false, err
	}
	return manifest, true, nil
}

func (i *Inventory) scan(ctx context.Context, roots []string, maxAge time.Duration) (Manifest, error) {
	if err := i.ctx.Err(); err != nil {
		return Manifest{}, err
	}
	roots = cleanRoots(roots)
	indices := make(map[string][]governance.ResolvedAgentsMD, len(roots))
	for _, root := range roots {
		index, err := i.read(ctx, root, maxAge)
		if err != nil {
			return Manifest{}, err
		}
		indices[root] = index
	}
	return i.buildManifest(ctx, roots, indices)
}

func (i *Inventory) buildManifest(ctx context.Context, roots []string, indices map[string][]governance.ResolvedAgentsMD) (Manifest, error) {
	out := Manifest{Surfaces: make([]Surface, 0, len(registry))}
	totalBytes := 0
	captured := make(map[string]string)
	for _, row := range registry {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		surface := scanSurface(row.ID, roots, indices)
		if surface.ReadError != nil {
			var denied *projectroot.CoverageDenied
			if errors.As(surface.ReadError, &denied) {
				root := fspath.CanonicalPath(denied.RootPath())
				i.mu.Lock()
				if entry := i.roots[root]; entry != nil {
					entry.denied = denied
				}
				i.mu.Unlock()
			}
			return Manifest{}, surface.ReadError
		}
		for _, file := range surface.Files {
			key := file.RootPath + "/" + file.Path
			if prior, ok := captured[key]; ok && prior != file.SHA256 {
				return Manifest{}, errors.New("project configuration changed during capture; open Trust again")
			}
			captured[key] = file.SHA256
			if len(captured) > maxTrustSnapshotFiles {
				return Manifest{}, errors.New("project configuration exceeds the 4096 file review limit")
			}
			totalBytes += len(file.Content)
		}
		if totalBytes > maxTrustSnapshotBytes {
			return Manifest{}, errors.New("project configuration exceeds the 32 MB review limit")
		}
		out.Surfaces = append(out.Surfaces, surface)
	}
	return out, nil
}

func (i *Inventory) changed(_ context.Context, ev repochange.Event) {
	if ev.Kind == repochange.IndexChanged {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.ctx.Err() != nil {
		return
	}
	for root, entry := range i.roots {
		projectRel, err := filepath.Rel(ev.ProjectDir, root)
		rootInsideEvent := err == nil && projectRel != ".." && !strings.HasPrefix(projectRel, ".."+string(filepath.Separator))
		eventRel, err := filepath.Rel(root, ev.ProjectDir)
		eventInsideRoot := err == nil && eventRel != ".." && !strings.HasPrefix(eventRel, ".."+string(filepath.Separator))
		if !rootInsideEvent && !eventInsideRoot {
			continue
		}
		if entry.full || len(ev.Paths) == 0 || ev.Kind == repochange.HeadMoved {
			entry.full = true
			clear(entry.dirty)
			if entry.flight != nil && !entry.flight.full {
				entry.gen++
				if entry.flight.cancel != nil {
					entry.flight.cancel()
				}
			}
			continue
		}
		for _, path := range ev.Paths {
			changed := filepath.Join(ev.ProjectDir, path)
			rel, err := filepath.Rel(root, changed)
			if err != nil {
				continue
			}
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				ancestor, err := filepath.Rel(changed, root)
				if err == nil && ancestor != ".." && !strings.HasPrefix(ancestor, ".."+string(filepath.Separator)) {
					entry.full = true
				}
				continue
			}
			entry.dirty[filepath.ToSlash(rel)] = struct{}{}
		}
		// A wide burst is re-read by the directories that hold it.
		if folded, ok := pathfold.Fold(entry.dirty, inventoryPaths, keepEither); ok {
			entry.dirty = folded
		} else {
			entry.full = true
		}
		if entry.full {
			clear(entry.dirty)
		}
	}
}

func keepEither(a, _ struct{}) struct{} { return a }

func (i *Inventory) peekOrSchedule(ctx context.Context, root string) ([]governance.ResolvedAgentsMD, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, false, err
	}
	if canonical := fspath.CanonicalPath(root); canonical != "" {
		root = canonical
	}
	repochange.EnsureRoot(ctx, root)
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.ctx.Err(); err != nil {
		return nil, false, err
	}
	entry := i.roots[root]
	if entry == nil {
		if len(i.roots) >= inventoryRoots*2 {
			return nil, false, nil
		}
		entry = &inventoryRoot{full: true, dirty: make(map[string]struct{})}
		i.roots[root] = entry
	}
	if entry.denied != nil {
		return nil, false, entry.denied
	}
	entry.touched = time.Now()
	if entry.flight == nil && (!entry.ready || entry.full || len(entry.dirty) > 0) {
		i.startFlightLocked(ctx, root, entry)
	}
	if !entry.ready {
		return nil, false, nil
	}
	return slices.Clone(entry.index), true, nil
}

func (i *Inventory) startFlightLocked(ctx context.Context, root string, entry *inventoryRoot) *inventoryFlight {
	full, dirty, previous := entry.full, entry.dirty, entry.index
	if _, rootChanged := dirty["."]; rootChanged {
		full = true
	}
	entry.gen++
	gen := entry.gen
	refreshCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	flight := &inventoryFlight{done: make(chan struct{}), full: full, gen: gen, cancel: cancel}
	entry.flight = flight
	entry.full, entry.dirty = false, make(map[string]struct{})
	i.refreshes.Go(func() {
		i.refresh(refreshCtx, cancel, root, entry, flight, full, dirty, previous)
	})
	return flight
}

func (i *Inventory) read(ctx context.Context, root string, maxAge time.Duration) ([]governance.ResolvedAgentsMD, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if canonical := fspath.CanonicalPath(root); canonical != "" {
		root = canonical
	}
	repochange.EnsureRoot(ctx, root)
	for {
		flight, index, err := i.join(ctx, root, maxAge)
		if flight == nil {
			return index, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
		}
		if !flight.superseded {
			return slices.Clone(flight.index), flight.err
		}
	}
}

// join answers from the cached index or returns the flight the caller must
// wait for.
func (i *Inventory) join(ctx context.Context, root string, maxAge time.Duration) (*inventoryFlight, []governance.ResolvedAgentsMD, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err := i.ctx.Err(); err != nil {
			return nil, nil, err
		}
		entry := i.roots[root]
		if entry == nil {
			if len(i.roots) >= inventoryRoots*2 {
				return nil, nil, errors.New("project inventory is busy; retry after discovery completes")
			}
			entry = &inventoryRoot{full: true, dirty: make(map[string]struct{})}
			i.roots[root] = entry
		}
		if denied := entry.denied; denied != nil {
			i.mu.Unlock()
			changed := denied.AccessChanged()
			i.mu.Lock()
			if i.roots[root] != entry {
				continue
			}
			if entry.denied == denied {
				if !changed {
					return nil, nil, denied
				}
				entry.denied, entry.ready, entry.full = nil, false, true
			}
		}
		entry.touched = time.Now()
		coverage := i.coverage(root)
		// A full walk already in flight revalidates the root when it lands.
		revalidating := entry.flight != nil && entry.flight.full
		if (!coverage.Complete || !coverage.Recursive) && !revalidating && time.Since(entry.validated) >= repochange.CoverageRevalidationInterval {
			entry.full = true
		}
		if entry.ready && !entry.full && len(entry.dirty) == 0 && entry.flight == nil {
			return nil, slices.Clone(entry.index), nil
		}
		// A recent index answers a status read; pending changes wait for the first read past the window.
		if entry.ready && maxAge > 0 && time.Since(entry.validated) < maxAge {
			return nil, slices.Clone(entry.index), nil
		}
		if entry.flight != nil {
			return entry.flight, nil, nil
		}
		return i.startFlightLocked(ctx, root, entry), nil, nil
	}
}

func (i *Inventory) refresh(ctx context.Context, cancel context.CancelFunc, root string, entry *inventoryRoot, flight *inventoryFlight, full bool, dirty map[string]struct{}, previous []governance.ResolvedAgentsMD) {
	stop := context.AfterFunc(i.ctx, cancel) //nolint:contextcheck // Inventory shutdown cancels discovery shared by independently cancelable readers.
	defer stop()
	defer cancel()
	select {
	case i.slots <- struct{}{}:
		flight.index, flight.err = i.reconcile(ctx, root, full, dirty, previous)
		<-i.slots
	case <-ctx.Done():
		flight.err = ctx.Err()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if entry.flight == flight {
		entry.flight = nil
	}
	flight.superseded = i.roots[root] != entry || entry.gen != flight.gen
	superseded := flight.superseded || ctx.Err() != nil
	if flight.err == nil && !superseded {
		entry.index, entry.ready, entry.validated = flight.index, true, time.Now()
	} else if flight.err != nil && !superseded {
		entry.full = true
		if denied := projectroot.DeniedCoverage(root, flight.err); denied != nil {
			entry.ready = false
			entry.denied = denied
			flight.err = denied
		}
	}
	close(flight.done)
	i.trim()
}

func (i *Inventory) reconcile(ctx context.Context, root string, full bool, dirty map[string]struct{}, previous []governance.ResolvedAgentsMD) ([]governance.ResolvedAgentsMD, error) {
	if full {
		return i.walk(ctx, root)
	}
	paths := make(map[string]struct{}, len(previous))
	for _, entry := range previous {
		paths[entry.Path] = struct{}{}
	}
	for rel := range dirty {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !inventoryPathVisible(rel) {
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil && info.Mode().IsRegular() {
			if filepath.Base(rel) == protectedpath.AgentsMDFileName {
				paths[rel] = struct{}{}
			}
			continue
		}
		for path := range paths {
			if path == rel || strings.HasPrefix(path, rel+"/") {
				delete(paths, path)
			}
		}
		if err != nil || !info.IsDir() {
			continue
		}
		found, err := i.walk(ctx, abs)
		if err != nil {
			return nil, err
		}
		for _, entry := range found {
			paths[filepath.ToSlash(filepath.Join(rel, entry.Path))] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	slices.Sort(ordered)
	index := make([]governance.ResolvedAgentsMD, 0, len(ordered))
	for _, path := range ordered {
		index = append(index, governance.ResolvedAgentsMD{Path: path})
	}
	return index, nil
}

func inventoryPathVisible(path string) bool {
	if path == "." {
		return true
	}
	parts := strings.Split(path, "/")
	for n, part := range parts {
		if part == ".." || part == "" || sandbox.IsHiddenName(part) || governance.ListIndexOmitDir(part) || sandbox.ShouldSkipDir(strings.Join(parts[:n+1], "/"), part) {
			return false
		}
	}
	return true
}

func (i *Inventory) trim() {
	bytes := 0
	for _, entry := range i.roots {
		for _, path := range entry.index {
			bytes += len(path.Path) + 32
		}
	}
	for len(i.roots) > inventoryRoots || bytes > inventoryBytes {
		coldest := ""
		for root, entry := range i.roots {
			if entry.flight == nil && (coldest == "" || entry.touched.Before(i.roots[coldest].touched)) {
				coldest = root
			}
		}
		if coldest == "" {
			return
		}
		for _, path := range i.roots[coldest].index {
			bytes -= len(path.Path) + 32
		}
		delete(i.roots, coldest)
	}
}
