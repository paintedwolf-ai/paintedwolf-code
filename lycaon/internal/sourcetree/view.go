package sourcetree

import (
	"context"
	"path"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

type Root struct {
	sourcecatalog.Root
	Label       string
	Unavailable bool
}

type View struct {
	live           liveView
	mu             sync.Mutex
	instanceID     string
	scope          pagedview.Scope
	roots          map[string]Root
	rootOrder      []Root
	demandReleases map[string]func()
	workerOrder    []WorkerWorkspace
	workersByKey   map[string]WorkerWorkspace
	workerMounts   map[string]*workerMount
	workerResolver WorkerWorkspaceResolver
	revision       string
	catalog        *sourcecatalog.Catalog
	rules          Rules
	review         *ReviewSet

	ctx                  context.Context
	cancel               context.CancelFunc
	workers              sync.WaitGroup
	notify               func()
	closed               bool
	loading              map[Address]chan struct{}
	workerLoadingPending map[Address]workerLoadRequest
	observeWorkerDir     func(ctx context.Context, projectID string, surrogate sourcecatalog.Root, dir string, read sourcecatalog.DirectoryRead) (sourcecatalog.DirectoryObservation, error)
	prepareDone          chan struct{}
	prepareCancel        context.CancelFunc
	prepareError         error
}

// New follows the host lifetime.
func New(ctx context.Context, scope pagedview.Scope, roots []Root, catalog *sourcecatalog.Catalog, notify func()) *View {
	lifetime, cancel := context.WithCancel(ctx)
	view := &View{
		instanceID:           uuid.NewString(),
		scope:                scope,
		roots:                make(map[string]Root),
		catalog:              catalog,
		ctx:                  lifetime,
		cancel:               cancel,
		notify:               notify,
		rootOrder:            append([]Root(nil), roots...),
		revision:             uuid.NewString(),
		loading:              make(map[Address]chan struct{}),
		workerLoadingPending: make(map[Address]workerLoadRequest),
		demandReleases:       make(map[string]func()),
		workersByKey:         make(map[string]WorkerWorkspace),
		workerMounts:         make(map[string]*workerMount),
	}
	for _, root := range roots {
		view.roots[root.ID] = root
		if root.OnDemand {
			continue
		}
		// An open view keeps its roots resident until its lifetime ends. A root
		// that cannot be held fails the catalog reads the view makes instead.
		if release, err := catalog.Trees.HoldRoot(lifetime, scope.Project, root.Root); err == nil {
			context.AfterFunc(lifetime, release)
		}
	}
	view.rules.roots = view.roots
	view.startLive()
	for _, root := range roots {
		if root.OnDemand {
			view.holdDemandRoot(lifetime, root)
		}
	}
	return view
}

// RulesBasis carries a displayed disclosure state and whether it supersedes
// the view's current state before the next change.
type RulesBasis struct {
	Rules   Rules
	Replace bool
}

// Disclose publishes an ordered set of changes as one intent revision.
func (v *View) Disclose(ctx context.Context, basis *RulesBasis, changes ...IntentEntry) error {
	return v.changeDisclosures(ctx, func(rules *Rules) []IntentEntry {
		if basis != nil && basis.Replace {
			roots := rules.roots
			*rules = basis.Rules.Clone()
			rules.limitToRoots(roots)
		}
		return changes
	})
}

func (v *View) Toggle(ctx context.Context, basis *RulesBasis, address Address, collapseDescendants bool) error {
	if !validAddress(address) {
		return ErrAddress
	}
	return v.changeDisclosures(ctx, func(rules *Rules) []IntentEntry {
		if basis != nil && basis.Replace {
			roots := rules.roots
			*rules = basis.Rules.Clone()
			rules.limitToRoots(roots)
		}
		open := rules.At(address).Open
		if open && collapseDescendants {
			return []IntentEntry{{Address: address, Disclosure: Disclosure{Open: false, Recursive: true}},
				{Address: address, Disclosure: Disclosure{Open: true}}}
		}
		return []IntentEntry{{Address: address, Disclosure: Disclosure{Open: !open}}}
	})
}

// Intent is bounded before host-closed boundaries are added; the disclosed
// rules then carry both under their own bounds.
const (
	maxIntentRules    = 2048
	maxIntentBytes    = 4 << 20
	maxDerivedRules   = 16384
	maxDisclosedBytes = 16 << 20
)

// changeDisclosures applies a change to the current rules and installs the
// result, retrying on the newer state when another change lands first.
// Boundary derivation reads the catalog, so it runs outside the view lock.
func (v *View) changeDisclosures(ctx context.Context, change func(*Rules) []IntentEntry) error {
	for {
		v.mu.Lock()
		if v.closed {
			v.mu.Unlock()
			return pagedview.ErrExpired
		}
		if err := ctx.Err(); err != nil {
			v.mu.Unlock()
			return err
		}
		basis := v.revision
		copy := v.rules.Clone()
		roots := v.roots
		workspaces := v.workersByKey
		v.mu.Unlock()
		rules := &copy
		changes := change(rules)
		for _, change := range changes {
			if !validAddress(change.Address) {
				return ErrAddress
			}
			if isWorkspaceAddress(change.Address) {
				if err := isValidWorkerAddress(change.Address, workspaces); err != nil {
					return err
				}
				if change.Disclosure.Recursive && change.Disclosure.Open {
					return ErrAddress
				}
				continue
			}
			root, ok := roots[change.Address.Root]
			if !ok {
				return ErrUnknownRoot
			}
			if root.OnDemand && change.Disclosure.Recursive && change.Disclosure.Open {
				return ErrAddress
			}
		}
		for _, change := range changes {
			rules.Set(change.Address, change.Disclosure)
		}
		if rules.count() > maxIntentRules || rules.bytes() > maxIntentBytes {
			return pagedview.ErrBudget
		}
		ready, err := v.deriveBoundaries(ctx, rules, roots)
		if err != nil {
			return err
		}
		var mountKeys []string
		var unmountKeys []string
		v.mu.Lock()
		if v.closed {
			v.mu.Unlock()
			return pagedview.ErrExpired
		}
		if v.revision != basis {
			v.mu.Unlock()
			continue
		}
		v.rules = *rules
		if len(changes) > 0 {
			v.revision = uuid.NewString()
			v.resetPreparationLocked()
		}
		for _, change := range changes {
			if isWorkspaceAddress(change.Address) {
				wsKey := change.Address.WorkspaceKey
				wsOpen := v.rules.At(Address{WorkspaceKey: wsKey, Root: wsKey, Path: "."}).Open
				if wsOpen {
					mountKeys = append(mountKeys, wsKey)
				} else {
					unmountKeys = append(unmountKeys, wsKey)
				}
				continue
			}
			if v.rules.At(change.Address).Open {
				v.loadLocked(v.roots[change.Address.Root].Root, change.Address.Path)
			}
		}
		v.mu.Unlock()
		for _, key := range unmountKeys {
			v.releaseWorkerMount(key)
		}
		for _, key := range mountKeys {
			if mountErr := v.ensureWorkerMount(ctx, key); mountErr != nil {
				// Leave disclosure state intact or return error if canceled.
				if ctx.Err() != nil {
					return mountErr
				}
			}
		}
		// Trigger interactive directory observation for newly opened worker directories.
		v.mu.Lock()
		if !v.closed {
			for _, change := range changes {
				if !isWorkspaceAddress(change.Address) {
					continue
				}
				mount := v.workerMounts[change.Address.WorkspaceKey]
				if mount == nil {
					continue
				}
				singleRoot := len(mount.roots) == 1
				if change.Address.Root == change.Address.WorkspaceKey {
					if singleRoot && v.rules.At(change.Address).Open {
						v.loadWorkerLocked(mount, mount.roots[0].captured.ID, mount.roots[0].surrogate, ".")
					}
					continue
				}
				if v.rules.At(change.Address).Open {
					for _, mr := range mount.roots {
						if mr.captured.ID == change.Address.Root {
							v.loadWorkerLocked(mount, mr.captured.ID, mr.surrogate, change.Address.Path)
							break
						}
					}
				}
			}
		}
		v.mu.Unlock()
		if !ready {
			// Rule installation can follow the catalog's final publication.
			v.wakeLive()
		}
		if len(changes) > 0 && v.notify != nil {
			v.notify()
		}
		return nil
	}
}

// deriveBoundaries closes the collapse boundaries beneath recursively open paths.
// It never waits; false means the opened directories are not yet listed.
func (v *View) deriveBoundaries(ctx context.Context, rules *Rules, roots map[string]Root) (bool, error) {
	anchors := rules.recursiveAnchors()
	if len(anchors) == 0 {
		rules.reconcileDerived(nil)
		return true, nil
	}
	wanted := make(map[Address]bool)
	for _, anchor := range anchors {
		root, ok := roots[anchor.Root]
		if !ok {
			continue
		}
		boundaries, ready, err := v.catalog.Directories.CollapseBoundaries(ctx, v.scope.Project, root.Root, anchor.Path)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, nil
		}
		for _, boundary := range boundaries {
			wanted[Address{Root: anchor.Root, Path: boundary}] = true
		}
	}
	rules.reconcileDerived(wanted)
	if rules.derivedCount() > maxDerivedRules || rules.bytes() > maxDisclosedBytes {
		return false, pagedview.ErrBudget
	}
	return true, nil
}

// refreshBoundaries installs boundaries the published structure can now name,
// including collapsed trees created after the command. Boundaries are not
// intent, so the intent revision stands and only the projection moves.
func (v *View) refreshBoundaries(ctx context.Context) {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	basis := v.revision
	rules := v.rules.Clone()
	roots := v.roots
	v.mu.Unlock()
	before := rules.Derived()
	ready, err := v.deriveBoundaries(ctx, &rules, roots)
	if err != nil || !ready || slices.Equal(before, rules.Derived()) {
		return
	}
	v.mu.Lock()
	if v.closed || v.revision != basis {
		v.mu.Unlock()
		return
	}
	v.rules = rules
	v.resetPreparationLocked()
	v.mu.Unlock()
	if v.notify != nil {
		v.notify()
	}
}

// Reveal installs the target's ancestors as one disclosure change.
func (v *View) Reveal(ctx context.Context, address Address) error {
	if !validAddress(address) {
		return ErrAddress
	}
	var parents []IntentEntry
	if isWorkspaceAddress(address) {
		parents = append(parents, IntentEntry{
			Address:    Address{WorkspaceKey: address.WorkspaceKey, Root: address.WorkspaceKey, Path: "."},
			Disclosure: Disclosure{Open: true},
		})
		if address.Root != address.WorkspaceKey {
			for dir := path.Dir(address.Path); ; dir = path.Dir(dir) {
				parents = append(parents, IntentEntry{
					Address:    Address{WorkspaceKey: address.WorkspaceKey, Root: address.Root, Path: dir},
					Disclosure: Disclosure{Open: true},
				})
				if dir == "." {
					break
				}
			}
		}
		return v.Disclose(ctx, nil, parents...)
	}
	for dir := path.Dir(address.Path); ; dir = path.Dir(dir) {
		parents = append(parents, IntentEntry{Address: Address{Root: address.Root, Path: dir}, Disclosure: Disclosure{Open: true}})
		if dir == "." {
			break
		}
	}
	return v.Disclose(ctx, nil, parents...)
}

func (v *View) loadLocked(root sourcecatalog.Root, dir string) <-chan struct{} {
	address := Address{Root: root.ID, Path: dir}
	if existing := v.loading[address]; existing != nil {
		return existing
	}
	done := make(chan struct{})
	v.loading[address] = done
	v.workers.Add(1)
	go v.load(root, dir, done)
	return done
}
func (v *View) load(root sourcecatalog.Root, dir string, done chan struct{}) {
	defer v.workers.Done()
	defer close(done)
	_, _ = v.catalog.Directories.ObserveDirectory(v.ctx, v.scope.Project, root, dir, sourcecatalog.DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	v.mu.Lock()
	delete(v.loading, Address{Root: root.ID, Path: dir})
	v.mu.Unlock()
	if v.notify != nil {
		v.notify()
	}
}

func (v *View) Close() {
	v.mu.Lock()
	v.closed = true
	v.cancel()
	for _, release := range v.demandReleases {
		release()
	}
	mounts := make([]*workerMount, 0, len(v.workerMounts))
	for key, mount := range v.workerMounts {
		mounts = append(mounts, mount)
		delete(v.workerMounts, key)
	}
	v.mu.Unlock()
	for _, mount := range mounts {
		mount.close()
	}
	for _, unsubscribe := range v.live.unsubscribe {
		unsubscribe()
	}
	v.workers.Wait()
	if v.review != nil {
		v.review.Close()
	}
}
