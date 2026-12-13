package sourcetree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
)

// SectionKind identifies one of the three static Files tree sections.
type SectionKind string

const (
	SectionProject SectionKind = "project"
	SectionOutside SectionKind = "outside"
	SectionWorkers SectionKind = "workers"
)

// Section marks the host row index where a section begins.
type Section struct {
	Kind  SectionKind
	Start int64
}

// WorkerWorkspace describes one visible worker workspace in the tree.
type WorkerWorkspace struct {
	WorkspaceKey   string
	WorkerRecordID string
	BindingJobID   string
	Label          string
	State          workerworkspace.State
	Incarnation    string
	Roots          []workerworkspace.Root
}

// MountedWorkerWorkspace is a live leased worker workspace acquired on disclosure.
type MountedWorkerWorkspace struct {
	BranchRoot  string
	Incarnation string
	Roots       []projectroot.RootRef
	Release     func()
	Compute     func(ctx context.Context) (*workerworkspace.ChangeMarks, error)
}

// WorkerWorkspaceResolver acquires live non-touching leases for disclosed worker
// workspaces.
type WorkerWorkspaceResolver interface {
	ResolveLive(ctx context.Context, workspaceKey, expectedIncarnation string) (*MountedWorkerWorkspace, error)
}

type mountedWorkerRoot struct {
	captured  projectroot.RootRef
	surrogate sourcecatalog.Root
	release   func()
}

type workerMount struct {
	workspaceKey string
	incarnation  string
	branchRoot   string
	roots        []mountedWorkerRoot
	releaseLease func()
	coalescer    *workerworkspace.ChangeCoalescer
	marks        *workerworkspace.ChangeMarks
	ctx          context.Context
	cancel       context.CancelFunc
}

type workerLoadRequest struct {
	mount     *workerMount
	surrogate sourcecatalog.Root
}

func (m *workerMount) close() {
	if m == nil {
		return
	}
	if m.cancel != nil {
		m.cancel()
	}
	if m.coalescer != nil {
		m.coalescer.Close()
	}
	for _, r := range m.roots {
		if r.release != nil {
			r.release()
		}
	}
	if m.releaseLease != nil {
		m.releaseLease()
	}
}

func surrogateRootID(viewInstanceID, workspaceKey, incarnation, capturedRootID string) string {
	sum := sha256.Sum256([]byte("worker-surrogate:" + viewInstanceID + ":" + workspaceKey + ":" + incarnation + ":" + capturedRootID))
	return "ww_" + hex.EncodeToString(sum[:16])
}

// SetWorkerWorkspaceResolver installs the live resolver used when disclosing
// Ready worker workspaces.
func (v *View) SetWorkerWorkspaceResolver(resolver WorkerWorkspaceResolver) {
	v.mu.Lock()
	v.workerResolver = resolver
	v.mu.Unlock()
}

// ReplaceWorkerWorkspaces updates the tree's Workers section while keeping
// project and outside disclosures intact. Workspaces with StateGone are
// omitted. Collapsed workspaces acquire no leases, scans, or subscriptions.
func (v *View) ReplaceWorkerWorkspaces(ctx context.Context, workspaces []WorkerWorkspace) (bool, error) {
	visible := make([]WorkerWorkspace, 0, len(workspaces))
	seen := make(map[string]bool, len(workspaces))
	for _, ws := range workspaces {
		if ws.State == workerworkspace.StateGone || ws.WorkspaceKey == "" {
			continue
		}
		if seen[ws.WorkspaceKey] {
			return false, ErrAddress
		}
		seen[ws.WorkspaceKey] = true
		visible = append(visible, ws)
	}

	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return false, pagedview.ErrExpired
	}
	if workerWorkspacesEqual(v.workerOrder, visible) {
		v.mu.Unlock()
		return false, nil
	}

	nextMap := make(map[string]WorkerWorkspace, len(visible))
	for _, ws := range visible {
		nextMap[ws.WorkspaceKey] = ws
	}

	// Release mounts for removed, non-ready, or incarnation-changed workspaces.
	var toClose []*workerMount
	var toRemount []WorkerWorkspace
	for key, mount := range v.workerMounts {
		next, exists := nextMap[key]
		if !exists || next.State != workerworkspace.StateReady || (next.Incarnation != "" && next.Incarnation != mount.incarnation) {
			delete(v.workerMounts, key)
			toClose = append(toClose, mount)
			if exists && next.State == workerworkspace.StateReady && v.rules.At(Address{WorkspaceKey: key, Root: key, Path: "."}).Open {
				toRemount = append(toRemount, next)
			}
		}
	}

	v.workerOrder = visible
	v.workersByKey = nextMap
	v.rules.limitToRootsAndWorkspaces(v.roots, nextMap)
	v.revision = uuid.NewString()
	v.resetPreparationLocked()
	v.mu.Unlock()

	for _, mount := range toClose {
		mount.close()
	}
	for _, ws := range toRemount {
		_ = v.ensureWorkerMount(ctx, ws.WorkspaceKey)
	}
	return true, nil
}

func workerWorkspacesEqual(a, b []WorkerWorkspace) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].WorkspaceKey != b[i].WorkspaceKey ||
			a[i].WorkerRecordID != b[i].WorkerRecordID ||
			a[i].BindingJobID != b[i].BindingJobID ||
			a[i].Label != b[i].Label ||
			a[i].State != b[i].State ||
			a[i].Incarnation != b[i].Incarnation ||
			!slices.Equal(a[i].Roots, b[i].Roots) {
			return false
		}
	}
	return true
}

// WorkerWorkspaceChangeSummary returns the latest computed ChangeMarks for a
// disclosed workspace, or nil if collapsed or not yet computed.
func (v *View) WorkerWorkspaceChangeMarks(workspaceKey string) *workerworkspace.ChangeMarks {
	v.mu.Lock()
	defer v.mu.Unlock()
	mount := v.workerMounts[workspaceKey]
	if mount == nil {
		return nil
	}
	return mount.marks
}

// RefreshWorkerWorkspace re-enumerates opened directories and coalesces a
// change-mark recomputation for a disclosed worker workspace.
// Collapsed workspaces are ignored without acquiring leases or running scans.
func (v *View) RefreshWorkerWorkspace(workspaceKey string, rootID string, dirs []string) {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	mount := v.workerMounts[workspaceKey]
	if mount == nil {
		v.mu.Unlock()
		return
	}
	singleRoot := len(mount.roots) == 1
	for _, mr := range mount.roots {
		if rootID != "" && mr.captured.ID != rootID {
			continue
		}
		targetDirs := dirs
		if len(targetDirs) == 0 {
			// Refresh all currently open directories under this root.
			targetDirs = v.openWorkerDirsLocked(workspaceKey, mr.captured.ID, singleRoot)
		}
		for _, dir := range targetDirs {
			if dir == "" {
				dir = "."
			}
			if !validAddress(Address{WorkspaceKey: workspaceKey, Root: mr.captured.ID, Path: dir}) {
				continue
			}
			if v.isWorkerDirOpenLocked(workspaceKey, mr.captured.ID, dir, singleRoot) {
				v.loadWorkerLocked(mount, mr.captured.ID, mr.surrogate, dir)
			}
		}
	}
	coalescer := mount.coalescer
	v.mu.Unlock()

	if coalescer != nil {
		coalescer.Trigger()
	}
}

func (v *View) isWorkerDirOpenLocked(workspaceKey, capturedRootID, dir string, singleRoot bool) bool {
	if !v.rules.At(Address{WorkspaceKey: workspaceKey, Root: workspaceKey, Path: "."}).Open {
		return false
	}
	for current := dir; ; current = path.Dir(current) {
		if current == "." {
			if singleRoot {
				return true
			}
			return v.rules.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: "."}).Open
		}
		if !v.rules.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: current}).Open {
			return false
		}
	}
}

func (v *View) openWorkerDirsLocked(workspaceKey, capturedRootID string, singleRoot bool) []string {
	var out []string
	if singleRoot || v.rules.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: "."}).Open {
		out = append(out, ".")
	}
	visitRules(v.rules.root, func(value ruleValue) {
		if value.address.WorkspaceKey == workspaceKey && value.address.Root == capturedRootID && value.address.Path != "." && value.open {
			if v.isWorkerDirOpenLocked(workspaceKey, capturedRootID, value.address.Path, singleRoot) {
				out = append(out, value.address.Path)
			}
		}
	})
	return out
}

func (v *View) loadWorkerLocked(mount *workerMount, capturedRootID string, surrogate sourcecatalog.Root, dir string) {
	if mount == nil || v.closed || v.ctx.Err() != nil {
		return
	}
	address := Address{WorkspaceKey: mount.workspaceKey, Root: capturedRootID, Path: dir}
	if v.loading[address] != nil {
		v.workerLoadingPending[address] = workerLoadRequest{mount: mount, surrogate: surrogate}
		return
	}
	done := make(chan struct{})
	v.loading[address] = done
	observe := v.observeWorkerDir
	if observe == nil {
		observe = v.catalog.Directories.ObserveDirectory
	}
	v.workers.Add(1)
	go func(currentMount *workerMount, currentSurrogate sourcecatalog.Root) {
		defer v.workers.Done()
		defer close(done)
		for {
			obsCtx := currentMount.ctx
			if obsCtx == nil {
				obsCtx = v.ctx
			}
			_, _ = observe(obsCtx, v.scope.Project, currentSurrogate, dir, sourcecatalog.DirectoryRead{Priority: 0})
			v.mu.Lock()
			pending, hasPending := v.workerLoadingPending[address]
			delete(v.workerLoadingPending, address)
			runNext := hasPending && !v.closed && v.ctx.Err() == nil &&
				pending.mount != nil &&
				v.workerMounts[address.WorkspaceKey] == pending.mount &&
				(pending.mount.ctx == nil || pending.mount.ctx.Err() == nil) &&
				v.isWorkerDirOpenLocked(address.WorkspaceKey, capturedRootID, dir, len(pending.mount.roots) == 1)
			if !runNext {
				delete(v.loading, address)
			}
			notify := v.notify
			closed := v.closed
			v.mu.Unlock()
			if notify != nil && !closed {
				notify()
			}
			if !runNext {
				return
			}
			currentMount = pending.mount
			currentSurrogate = pending.surrogate
		}
	}(mount, surrogate)
}

// ensureWorkerMount acquires a live lease, surrogate catalog roots, and change
// coalescer for a disclosed Ready worker workspace. Cancellation mid-acquisition
// releases everything acquired.
func (v *View) ensureWorkerMount(ctx context.Context, workspaceKey string) error {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return pagedview.ErrExpired
	}
	ws, exists := v.workersByKey[workspaceKey]
	if !exists || ws.State != workerworkspace.StateReady {
		v.mu.Unlock()
		return nil
	}
	if existing := v.workerMounts[workspaceKey]; existing != nil {
		if ws.Incarnation == "" || existing.incarnation == ws.Incarnation {
			v.mu.Unlock()
			return nil
		}
	}
	resolver := v.workerResolver
	viewInstanceID := v.instanceID
	v.mu.Unlock()

	if resolver == nil {
		return nil
	}

	mounted, err := resolver.ResolveLive(ctx, workspaceKey, ws.Incarnation)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		if mounted.Release != nil {
			mounted.Release()
		}
		return err
	}

	inc := mounted.Incarnation
	if inc == "" {
		inc = ws.Incarnation
	}
	mCtx, mCancel := context.WithCancel(v.ctx)
	m := &workerMount{
		workspaceKey: workspaceKey,
		incarnation:  inc,
		branchRoot:   mounted.BranchRoot,
		releaseLease: mounted.Release,
		ctx:          mCtx,
		cancel:       mCancel,
	}

	// Register view-private surrogate catalog roots.
	for _, captured := range mounted.Roots {
		if err := ctx.Err(); err != nil {
			m.close()
			return err
		}
		surrogate := sourcecatalog.Root{
			ID:       surrogateRootID(viewInstanceID, workspaceKey, inc, captured.ID),
			Path:     captured.Path,
			OnDemand: true,
		}
		unsubscribe := v.catalog.Directories.SubscribeNavigation(surrogate, v.wakeLive)
		releaseHold, holdErr := v.catalog.Trees.HoldRoot(ctx, v.scope.Project, surrogate)
		m.roots = append(m.roots, mountedWorkerRoot{
			captured:  captured,
			surrogate: surrogate,
			release: func() {
				unsubscribe()
				if holdErr == nil && releaseHold != nil {
					releaseHold()
				}
			},
		})
	}

	computeFn := mounted.Compute
	if computeFn == nil {
		rootsCopy := append([]projectroot.RootRef(nil), mounted.Roots...)
		branchRoot := mounted.BranchRoot
		computeFn = func(cctx context.Context) (*workerworkspace.ChangeMarks, error) {
			set, cErr := workspace.ComputeWorkerTreeChanges(cctx, branchRoot, rootsCopy)
			if cErr != nil {
				return workerworkspace.UnavailableChangeMarks(), cErr
			}
			return workerworkspace.BuildChangeMarks(set), nil
		}
	}

	m.coalescer = workerworkspace.NewChangeCoalescer(context.WithoutCancel(ctx), computeFn, func(marks *workerworkspace.ChangeMarks) {
		v.mu.Lock()
		if !v.closed && v.workerMounts[workspaceKey] == m {
			m.marks = marks
		}
		notify := v.notify
		v.mu.Unlock()
		if notify != nil {
			notify()
		}
	})

	var superseded *workerMount
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		m.close()
		return pagedview.ErrExpired
	}
	currentWS, stillExists := v.workersByKey[workspaceKey]
	stillOpen := v.rules.At(Address{WorkspaceKey: workspaceKey, Root: workspaceKey, Path: "."}).Open
	if !stillExists || currentWS.State != workerworkspace.StateReady || !stillOpen {
		v.mu.Unlock()
		m.close()
		return nil
	}
	superseded = v.workerMounts[workspaceKey]
	v.workerMounts[workspaceKey] = m
	v.resetPreparationLocked()
	v.mu.Unlock()

	if superseded != nil {
		superseded.close()
	}
	m.coalescer.Trigger()
	return nil
}

func (v *View) releaseWorkerMount(workspaceKey string) {
	v.mu.Lock()
	mount := v.workerMounts[workspaceKey]
	delete(v.workerMounts, workspaceKey)
	v.mu.Unlock()
	if mount != nil {
		mount.close()
	}
}

// workerWorkspaceProjection holds one worker workspace's snapshot state.
type workerWorkspaceProjection struct {
	workspace WorkerWorkspace
	expanded  bool
	mounted   bool
	roots     []workerRootProjection
	marks     *workerworkspace.ChangeMarks
	rows      int64
}

type workerRootProjection struct {
	captured   projectroot.RootRef
	surrogate  sourcecatalog.Root
	projection Projection
	rows       int64
}

func (w *workerWorkspaceProjection) workspaceRow() Row {
	row := Row{
		Address:        Address{WorkspaceKey: w.workspace.WorkspaceKey, Root: w.workspace.WorkspaceKey, Path: "."},
		Name:           w.workspace.Label,
		Kind:           "workspace",
		Depth:          0,
		Expanded:       w.expanded,
		WorkspaceKey:   w.workspace.WorkspaceKey,
		WorkspaceState: w.workspace.State,
		Incarnation:    w.workspace.Incarnation,
	}
	if w.expanded && w.marks != nil && w.marks.Ready {
		if w.marks.Unavailable {
			row.ChangesUnavailable = true
		} else {
			summary := w.marks.Summary
			row.ChangeSummary = &summary
		}
	}
	return row
}

func (w *workerWorkspaceProjection) frameRows(ctx context.Context, start int64, limit int) ([]Row, []Ancestor, error) {
	if limit <= 0 || start >= w.rows {
		return nil, nil, nil
	}
	var out []Row
	var firstAncestors []Ancestor
	wsRow := w.workspaceRow()

	if start == 0 {
		out = append(out, wsRow)
		if len(out) >= limit || !w.expanded || !w.mounted {
			return out, nil, nil
		}
	}

	wsAncestor := Ancestor{
		Address: wsRow.Address,
		Name:    wsRow.Name,
		Kind:    "workspace",
		Depth:   0,
		Index:   0,
		End:     w.rows,
		Deleted: wsRow.Deleted,
	}

	if len(w.roots) == 1 {
		// Single-root workspace: catalog root "." is merged into the workspace row at index 0.
		// Catalog child rows start at catalog rank 1, which maps to workspace rank 1.
		rp := &w.roots[0]
		catOffset := start
		if catOffset == 0 {
			catOffset = 1
		}
		if catOffset < rp.rows {
			rows, err := rp.projection.frameRows(ctx, catOffset, limit-len(out), rp.rows)
			if err != nil {
				return nil, nil, err
			}
			if len(rows) > 0 && len(out) == 0 {
				anc, err := rp.projection.Ancestors(ctx, rows[0])
				if err != nil {
					return nil, nil, err
				}
				firstAncestors = append(firstAncestors, wsAncestor)
				for _, a := range anc {
					if a.Address.Path == "." {
						continue
					}
					firstAncestors = append(firstAncestors, a)
				}
			}
			out = append(out, rows...)
		}
		return out, firstAncestors, nil
	}

	// Multi-root workspace: row 0 is workspace, followed by each captured root at depth 1+.
	base := int64(1)
	for i := range w.roots {
		rp := &w.roots[i]
		if start >= base+rp.rows {
			base += rp.rows
			continue
		}
		subStart := max(int64(0), start-base)
		rows, err := rp.projection.frameRows(ctx, subStart, limit-len(out), rp.rows)
		if err != nil {
			return nil, nil, err
		}
		for j := range rows {
			rows[j].Depth++
			if rows[j].Address.Path == "." && rows[j].Kind == "directory" {
				rows[j].Name = rp.captured.Label
			}
		}
		if len(rows) > 0 && len(out) == 0 {
			firstAncestors = append(firstAncestors, wsAncestor)
			anc, err := rp.projection.Ancestors(ctx, rows[0])
			if err != nil {
				return nil, nil, err
			}
			for _, a := range anc {
				a.Depth++
				a.Index += base
				a.End += base
				if a.Address.Path == "." {
					a.Name = rp.captured.Label
				}
				firstAncestors = append(firstAncestors, a)
			}
		}
		out = append(out, rows...)
		if len(out) >= limit {
			break
		}
		base += rp.rows
	}
	return out, firstAncestors, nil
}

func (w *workerWorkspaceProjection) locate(ctx context.Context, address Address) (Location, error) {
	wsAddr := Address{WorkspaceKey: w.workspace.WorkspaceKey, Root: w.workspace.WorkspaceKey, Path: "."}
	if address.Root == w.workspace.WorkspaceKey {
		if address.Path != "." {
			return Location{}, ErrAddress
		}
		return Location{Address: wsAddr, Index: 0, Visible: true}, nil
	}
	// Validate that address.Root is one of the workspace's known captured roots.
	knownRoot := false
	for _, r := range w.workspace.Roots {
		if r.CapturedRootID == address.Root {
			knownRoot = true
			break
		}
	}
	if !knownRoot && w.mounted {
		for _, rp := range w.roots {
			if rp.captured.ID == address.Root {
				knownRoot = true
				break
			}
		}
	}
	if !knownRoot {
		return Location{}, ErrUnknownRoot
	}
	if !w.expanded || !w.mounted {
		return Location{Address: wsAddr, Index: 0, Visible: false}, nil
	}
	if len(w.roots) == 1 {
		rp := &w.roots[0]
		if address.Path == "." {
			return Location{Address: wsAddr, Index: 0, Visible: true}, nil
		}
		loc, err := rp.projection.Locate(ctx, address.Path)
		if err != nil {
			return Location{}, err
		}
		if loc.Address.Path == "." {
			loc.Address = wsAddr
		}
		return loc, nil
	}
	base := int64(1)
	for i := range w.roots {
		rp := &w.roots[i]
		if rp.captured.ID == address.Root {
			loc, err := rp.projection.Locate(ctx, address.Path)
			if err != nil {
				return Location{}, err
			}
			loc.Index += base
			return loc, nil
		}
		base += rp.rows
	}
	return Location{}, ErrUnknownRoot
}

// isValidWorkerAddress validates an address that targets a worker workspace.
func isValidWorkerAddress(address Address, workspaces map[string]WorkerWorkspace) error {
	ws, exists := workspaces[address.WorkspaceKey]
	if !exists {
		return ErrUnknownRoot
	}
	if address.Root == address.WorkspaceKey {
		if address.Path != "." {
			return ErrAddress
		}
		return nil
	}
	for _, r := range ws.Roots {
		if r.CapturedRootID == address.Root {
			return nil
		}
	}
	return ErrUnknownRoot
}

func sortMountedRoots(roots []mountedWorkerRoot) {
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].surrogate.Path == roots[j].surrogate.Path {
			return roots[i].surrogate.ID < roots[j].surrogate.ID
		}
		return roots[i].surrogate.Path < roots[j].surrogate.Path
	})
}

func workerMarksRevision(marks *workerworkspace.ChangeMarks) string {
	if marks == nil {
		return ""
	}
	return marks.Revision
}

func decorateWorkerRow(row *Row, marks *workerworkspace.ChangeMarks) {
	if marks == nil || !marks.Ready || marks.Unavailable {
		return
	}
	key := workerworkspace.RootPath{RootID: row.Address.Root, Path: row.Address.Path}
	if row.Kind == "file" {
		if fm, ok := marks.Files[key]; ok {
			row.WorkerChange = fm.Kind
			row.RenamedFrom = fm.RenamedFrom
		}
		return
	}
	if row.Kind == "directory" {
		if marks.Dirs[key] {
			row.ContainsChanges = true
		}
	}
}

// isWorkspaceAddress reports whether address targets a worker workspace.
func isWorkspaceAddress(address Address) bool {
	return address.WorkspaceKey != ""
}
