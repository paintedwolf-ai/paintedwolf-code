package projectcontrib

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/projectroot"
)

const inventoryRoots = 16
const inventoryPaths = 1 << 18

type inventoryRoot struct {
	index guidanceIndex
	// listed is the answer of the last completed refresh.
	listed    []governance.ResolvedAgentsMD
	paths     int
	ready     bool
	validated time.Time
	touched   time.Time
	flight    *inventoryFlight
	denied    *projectroot.CoverageDenied
}

type inventoryFlight struct {
	done chan struct{}
	// began orders the start of the comparison against each reader's request;
	// zero means that it has not started.
	began uint64
	index []governance.ResolvedAgentsMD
	err   error
}

// Inventory caches discovery paths and captures fresh file bytes on each scan.
type Inventory struct {
	mu        sync.Mutex
	roots     map[string]*inventoryRoot
	order     uint64
	ctx       context.Context
	cancel    context.CancelFunc
	refreshes sync.WaitGroup
	slots     chan struct{}
	list      func(*os.File) ([]fs.DirEntry, error)
	now       func() time.Time
}

func NewInventory() *Inventory {
	i := &Inventory{roots: make(map[string]*inventoryRoot), slots: make(chan struct{}, 2), list: listFolder, now: time.Now}
	i.ctx, i.cancel = context.WithCancel(context.Background())
	return i
}

// Close stops admission and waits for active discovery to return.
func (i *Inventory) Close() {
	i.mu.Lock()
	i.cancel()
	i.mu.Unlock()
	i.refreshes.Wait()
}

// Scan joins the directory index, current on disk as of the call, with the
// current contributed bytes.
func (i *Inventory) Scan(ctx context.Context, roots []string) (Manifest, error) {
	return i.scan(ctx, roots, 0)
}

// ScanRecent reuses an index validated within maxAge without comparing it with the disk.
// Status reads use it; reads that record or act on the inventory use Scan.
func (i *Inventory) ScanRecent(ctx context.Context, roots []string, maxAge time.Duration) (Manifest, error) {
	return i.scan(ctx, roots, maxAge)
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

func (i *Inventory) read(ctx context.Context, root string, maxAge time.Duration) ([]governance.ResolvedAgentsMD, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if canonical := fspath.CanonicalPath(root); canonical != "" {
		root = canonical
	}
	i.mu.Lock()
	i.order++
	asked := i.order
	i.mu.Unlock()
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
		// A refresh that began before this request may have missed a change made
		// between the two.
		if flight.began > asked {
			return slices.Clone(flight.index), flight.err
		}
	}
}

// join returns a recent index when maxAge allows it, or the refresh to wait for.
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
			entry = &inventoryRoot{index: guidanceIndex{list: i.list}}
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
				entry.denied, entry.ready = nil, false
			}
		}
		now := i.now()
		entry.touched = now
		if entry.ready && maxAge > 0 && now.Sub(entry.validated) < maxAge {
			return nil, slices.Clone(entry.listed), nil
		}
		if entry.flight == nil {
			entry.flight = &inventoryFlight{done: make(chan struct{})}
			flight := entry.flight
			i.refreshes.Go(func() { i.refresh(root, entry, flight) }) // Independently cancelable readers share it; inventory shutdown cancels it.
		}
		return entry.flight, nil, nil
	}
}

func (i *Inventory) refresh(root string, entry *inventoryRoot, flight *inventoryFlight) {
	select {
	case i.slots <- struct{}{}:
		i.mu.Lock()
		i.order++
		flight.began = i.order
		i.mu.Unlock()
		flight.err = entry.index.refresh(i.ctx, root)
		<-i.slots
	case <-i.ctx.Done():
		flight.err = i.ctx.Err()
	}
	if flight.err == nil {
		flight.index = entry.index.resolved()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	entry.flight = nil
	entry.ready = flight.err == nil
	entry.listed, entry.paths, entry.validated = flight.index, entry.index.evidence.Len(), i.now()
	if denied := projectroot.DeniedCoverage(root, flight.err); denied != nil {
		entry.denied = denied
		flight.err = denied
	}
	close(flight.done)
	i.trim()
}

func (i *Inventory) trim() {
	paths := 0
	for _, entry := range i.roots {
		paths += entry.paths
	}
	for len(i.roots) > inventoryRoots || paths > inventoryPaths {
		coldest := ""
		for root, entry := range i.roots {
			if entry.flight == nil && (coldest == "" || entry.touched.Before(i.roots[coldest].touched)) {
				coldest = root
			}
		}
		if coldest == "" {
			return
		}
		paths -= i.roots[coldest].paths
		delete(i.roots, coldest)
	}
}
