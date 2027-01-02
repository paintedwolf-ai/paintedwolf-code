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
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

type Root struct {
	sourcecatalog.Root
	Label       string
	Unavailable bool
	// Worker is the workspace key of the worker whose row holds this root.
	Worker string
}

type View struct {
	live           liveView
	mu             sync.Mutex
	instanceID     string
	scope          pagedview.Scope
	roots          map[string]Root
	rootOrder      []Root
	demandReleases map[string]func()
	workerChat     string
	workerOrder    []WorkerWorkspace
	workersByKey   map[string]WorkerWorkspace
	workerMounts   map[string]*workerMount
	workerResolver WorkerWorkspaceResolver
	revision       string
	catalog        *sourcecatalog.Catalog
	rules          Rules
	review         *ReviewSet

	ctx             context.Context
	cancel          context.CancelFunc
	workers         sync.WaitGroup
	notify          func()
	closed          bool
	loading         map[Address]struct{}
	relistPending   map[Address]bool
	prepareDone     chan struct{}
	prepareCancel   context.CancelFunc
	prepareError    error
	prepareSeq      uint64
	prepareCoverage func(context.Context) error
	// unread names the folders whose last listing failed.
	unread unreadFolders
	// remounting is set while open workers without a mount are leased again.
	remounting bool
}

// New follows the host lifetime.
func New(ctx context.Context, scope pagedview.Scope, roots []Root, catalog *sourcecatalog.Catalog, notify func()) *View {
	lifetime, cancel := context.WithCancel(ctx)
	view := &View{
		instanceID:     uuid.NewString(),
		scope:          scope,
		roots:          make(map[string]Root),
		catalog:        catalog,
		ctx:            lifetime,
		cancel:         cancel,
		notify:         notify,
		rootOrder:      append([]Root(nil), roots...),
		revision:       uuid.NewString(),
		loading:        make(map[Address]struct{}),
		relistPending:  make(map[Address]bool),
		unread:         make(unreadFolders),
		demandReleases: make(map[string]func()),
		workersByKey:   make(map[string]WorkerWorkspace),
		workerMounts:   make(map[string]*workerMount),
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

// Disclose publishes an ordered set of changes as one intent revision. Changes
// that leave every rule as it was keep the revision.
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

// DiscloseIfUnset applies each change whose address has no explicit rule in
// this view yet, leaving any rule already chosen by the user untouched.
func (v *View) DiscloseIfUnset(ctx context.Context, changes ...IntentEntry) error {
	if len(changes) == 0 {
		return nil
	}
	return v.changeDisclosures(ctx, func(rules *Rules) []IntentEntry {
		var unset []IntentEntry
		for _, change := range changes {
			if !rules.At(change.Address).Explicit {
				unset = append(unset, change)
			}
		}
		return unset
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

// checkChanges refuses changes that name no visible place or open too much at once.
func checkChanges(changes []IntentEntry, roots map[string]Root, workspaces map[string]WorkerWorkspace) error {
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
	return nil
}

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
		if err := checkChanges(changes, roots, workspaces); err != nil {
			return err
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

		// Stage any newly opened Ready worker mounts before installing rules or
		// advancing revision so cancellation never leaves unreceipted intent.
		type stagedMount struct {
			key   string
			ws    WorkerWorkspace
			mount *workerMount
		}
		var staged []stagedMount
		closeStaged := func() {
			for _, sm := range staged {
				sm.mount.close()
			}
			staged = nil
		}
		seenMount := make(map[string]bool)
		v.mu.Lock()
		resolver := v.workerResolver
		chatID := v.workerChat
		viewInstanceID := v.instanceID
		var toStage []WorkerWorkspace
		if !v.closed && resolver != nil {
			for _, change := range changes {
				if !isWorkspaceAddress(change.Address) {
					continue
				}
				wsKey := change.Address.WorkspaceKey
				if seenMount[wsKey] || !rules.At(Address{WorkspaceKey: wsKey, Root: wsKey, Path: "."}).Open {
					continue
				}
				seenMount[wsKey] = true
				ws, exists := v.workersByKey[wsKey]
				if !exists || ws.State != workerworkspace.StateReady {
					continue
				}
				if existing := v.workerMounts[wsKey]; existing != nil && (ws.Incarnation == "" || existing.incarnation == ws.Incarnation) {
					continue
				}
				toStage = append(toStage, ws)
			}
		}
		v.mu.Unlock()
		for _, ws := range toStage {
			m, mountErr := v.buildWorkerMount(ctx, resolver, chatID, viewInstanceID, ws)
			if mountErr != nil {
				if ctx.Err() != nil {
					closeStaged()
					return mountErr
				}
				continue
			}
			staged = append(staged, stagedMount{key: ws.WorkspaceKey, ws: ws, mount: m})
		}

		var unmountKeys []string
		var superseded []*workerMount
		var installed []*workerMount
		v.mu.Lock()
		if v.closed {
			v.mu.Unlock()
			closeStaged()
			return pagedview.ErrExpired
		}
		if v.revision != basis {
			v.mu.Unlock()
			closeStaged()
			continue
		}
		staleMount := false
		for _, sm := range staged {
			cur, exists := v.workersByKey[sm.key]
			if !exists || cur.State != workerworkspace.StateReady || !workerWorkspaceBindingMatches(sm.ws, cur) || (cur.Incarnation != "" && cur.Incarnation != sm.mount.incarnation) {
				staleMount = true
				break
			}
		}
		if staleMount {
			v.mu.Unlock()
			closeStaged()
			continue
		}
		if !v.rules.sameIntent(rules) {
			v.revision = uuid.NewString()
			v.resetPreparationLocked()
		} else if len(staged) > 0 || !slices.Equal(v.rules.Derived(), rules.Derived()) {
			v.resetPreparationLocked()
		}
		v.rules = *rules
		for _, sm := range staged {
			if prev := v.workerMounts[sm.key]; prev != nil {
				superseded = append(superseded, prev)
			}
			v.workerMounts[sm.key] = sm.mount
			installed = append(installed, sm.mount)
		}
		for _, change := range changes {
			if isWorkspaceAddress(change.Address) {
				wsKey := change.Address.WorkspaceKey
				if !v.rules.At(Address{WorkspaceKey: wsKey, Root: wsKey, Path: "."}).Open {
					unmountKeys = append(unmountKeys, wsKey)
				}
				continue
			}
			if v.rules.At(change.Address).Open {
				v.loadLocked(v.roots[change.Address.Root].Root, change.Address.Path, false)
			}
		}
		v.mu.Unlock()
		for _, prev := range superseded {
			prev.close()
		}
		for _, key := range unmountKeys {
			v.releaseWorkerMount(key)
		}
		for _, m := range installed {
			m.coalescer.Trigger()
		}
		v.loadOpenedWorkerDirectories(changes)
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

// loadOpenedWorkerDirectories starts observing the worker directories a change opened.
func (v *View) loadOpenedWorkerDirectories(changes []IntentEntry) {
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
					mount.loadLocked(v, mount.roots[0], ".")
				}
				continue
			}
			if v.rules.At(change.Address).Open {
				for _, mr := range mount.roots {
					if mr.captured.ID == change.Address.Root {
						mount.loadLocked(v, mr, change.Address.Path)
						break
					}
				}
			}
		}
	}
	v.mu.Unlock()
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
	v.mu.Lock()
	worker := v.roots[address.Root].Worker
	v.mu.Unlock()
	if worker != "" {
		parents = append(parents, IntentEntry{Address: workerRowAddress(worker), Disclosure: Disclosure{Open: true}})
	}
	for dir := path.Dir(address.Path); ; dir = path.Dir(dir) {
		parents = append(parents, IntentEntry{Address: Address{Root: address.Root, Path: dir}, Disclosure: Disclosure{Open: true}})
		if dir == "." {
			break
		}
	}
	return v.Disclose(ctx, nil, parents...)
}

func (v *View) loadLocked(root sourcecatalog.Root, dir string, relist bool) {
	address := Address{Root: root.ID, Path: dir}
	if _, reading := v.loading[address]; reading {
		if relist {
			v.relistPending[address] = true
		}
		return
	}
	v.loading[address] = struct{}{}
	delete(v.relistPending, address)
	v.workers.Add(1)
	go v.load(root, dir, relist)
}

func (v *View) load(root sourcecatalog.Root, dir string, relist bool) {
	defer v.workers.Done()
	address := Address{Root: root.ID, Path: dir}
	for {
		observe := v.catalog.Directories.ObserveDirectory
		if relist {
			observe = v.catalog.Directories.RelistDirectory
		}
		listing, err := observe(v.ctx, v.scope.Project, root, dir, sourcecatalog.DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		v.mu.Lock()
		v.unread.note(address, listing, err)
		if !v.closed && v.relistPending[address] {
			delete(v.relistPending, address)
			relist = true
			v.mu.Unlock()
			continue
		}
		delete(v.loading, address)
		v.mu.Unlock()
		if v.notify != nil {
			v.notify()
		}
		return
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
	v.unfollowAll()
	for _, unsubscribe := range v.live.unsubscribe {
		unsubscribe()
	}
	v.workers.Wait()
	if v.review != nil {
		v.review.Close()
	}
}
