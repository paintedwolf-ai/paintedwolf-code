package sourcetree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/workerworkspace"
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
// workspaces. The tree names the chat whose workers it shows; callers of the tree
// may hold their own locks, so a resolver must not ask them for it.
type WorkerWorkspaceResolver interface {
	ResolveLive(ctx context.Context, scope pagedview.Scope, chatID string, workspace WorkerWorkspace) (*MountedWorkerWorkspace, error)
}

type mountedWorkerRoot struct {
	captured  projectroot.RootRef
	surrogate sourcecatalog.Root
	release   func()
}

type workerMount struct {
	loading      map[Address]bool // presence means reading, true requests a follow-up
	unread       map[Address]bool // folders whose last listing failed
	workspaceKey string
	incarnation  string
	branchRoot   string
	roots        []mountedWorkerRoot
	releaseLease func()
	coalescer    *workerworkspace.ChangeCoalescer
	marks        *workerworkspace.ChangeMarks
}

func (m *workerMount) close() {
	if m == nil {
		return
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

// ReplaceWorkerWorkspaces shows the workers of chatID in the Workers section while keeping
// project and outside disclosures intact. Workspaces with StateGone are
// omitted. Collapsed workspaces acquire no leases, scans, or subscriptions.
func (v *View) ReplaceWorkerWorkspaces(ctx context.Context, chatID string, workspaces []WorkerWorkspace) (bool, error) {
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
	v.workerChat = chatID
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
	remounted := make(map[string]bool)
	for key, mount := range v.workerMounts {
		next, exists := nextMap[key]
		if !exists || next.State != workerworkspace.StateReady || (next.Incarnation != "" && next.Incarnation != mount.incarnation) {
			delete(v.workerMounts, key)
			toClose = append(toClose, mount)
			if exists && next.State == workerworkspace.StateReady && v.rules.At(Address{WorkspaceKey: key, Root: key, Path: "."}).Open {
				toRemount = append(toRemount, next)
				remounted[key] = true
			}
		}
	}
	// Remount open workspaces that transitioned back to Ready after recovery.
	for _, next := range visible {
		key := next.WorkspaceKey
		if remounted[key] || next.State != workerworkspace.StateReady || v.workerMounts[key] != nil {
			continue
		}
		if v.rules.At(Address{WorkspaceKey: key, Root: key, Path: "."}).Open {
			toRemount = append(toRemount, next)
			remounted[key] = true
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

func workerWorkspaceBindingMatches(a, b WorkerWorkspace) bool {
	return a.WorkspaceKey == b.WorkspaceKey &&
		a.WorkerRecordID == b.WorkerRecordID &&
		a.BindingJobID == b.BindingJobID &&
		a.Incarnation == b.Incarnation &&
		slices.Equal(a.Roots, b.Roots)
}

// buildWorkerMount resolves and builds a workerMount for ws outside v.mu.
func (v *View) buildWorkerMount(ctx context.Context, resolver WorkerWorkspaceResolver, chatID, viewInstanceID string, ws WorkerWorkspace) (*workerMount, error) {
	mounted, err := resolver.ResolveLive(ctx, v.scope, chatID, ws)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		if mounted.Release != nil {
			mounted.Release()
		}
		return nil, err
	}

	inc := mounted.Incarnation
	if inc == "" {
		inc = ws.Incarnation
	}
	m := &workerMount{
		loading:      make(map[Address]bool),
		unread:       make(map[Address]bool),
		workspaceKey: ws.WorkspaceKey,
		incarnation:  inc,
		branchRoot:   mounted.BranchRoot,
		releaseLease: mounted.Release,
	}

	// Register view-private surrogate catalog roots.
	for _, captured := range mounted.Roots {
		if err := ctx.Err(); err != nil {
			m.close()
			return nil, err
		}
		surrogate := sourcecatalog.Root{
			ID:       surrogateRootID(viewInstanceID, ws.WorkspaceKey, inc, captured.ID),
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

	m.coalescer = workerworkspace.NewChangeCoalescer(context.WithoutCancel(ctx), mounted.Compute, func(marks *workerworkspace.ChangeMarks) {
		v.mu.Lock()
		if !v.closed && v.workerMounts[ws.WorkspaceKey] == m {
			m.marks = marks
		}
		notify := v.notify
		v.mu.Unlock()
		if notify != nil {
			notify()
		}
	})
	return m, nil
}

// ensureWorkerMount acquires a live lease, surrogate catalog roots, and change
// coalescer for a disclosed Ready worker workspace. Cancellation mid-acquisition
// releases everything acquired.
func (v *View) ensureWorkerMount(ctx context.Context, workspaceKey string) error {
	for {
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
		chatID := v.workerChat
		viewInstanceID := v.instanceID
		v.mu.Unlock()

		if resolver == nil {
			return nil
		}

		m, err := v.buildWorkerMount(ctx, resolver, chatID, viewInstanceID, ws)
		if err != nil {
			return err
		}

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
		if !workerWorkspaceBindingMatches(ws, currentWS) || (currentWS.Incarnation != "" && currentWS.Incarnation != m.incarnation) {
			v.mu.Unlock()
			m.close()
			continue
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

// workerWorkspaceProjection holds one worker workspace's snapshot state. Below
// its row come the worker's own folders, then its copy of the project.
type workerWorkspaceProjection struct {
	workspace WorkerWorkspace
	open      bool
	mounted   bool
	expanded  bool
	folders   []rootProjection
	roots     []workerRootProjection
	marks     *workerworkspace.ChangeMarks
	rows      int64
}

// workerSegment is one root below a worker's row. The only root of a project
// copy has no row of its own: its children sit directly below the worker.
type workerSegment struct {
	id         string
	label      string
	projection *Projection
	total      int64
	merged     bool
}

func (s workerSegment) rows() int64 { return s.total - s.hidden() }

func (s workerSegment) hidden() int64 {
	if s.merged {
		return 1
	}
	return 0
}

// segments lists the roots an open worker row shows.
func (w *workerWorkspaceProjection) segments() []workerSegment {
	if !w.expanded {
		return nil
	}
	out := make([]workerSegment, 0, len(w.folders)+len(w.roots))
	for i := range w.folders {
		folder := &w.folders[i]
		out = append(out, workerSegment{id: folder.root.ID, label: folder.root.Label, projection: &folder.projection, total: folder.rows})
	}
	for i := range w.roots {
		root := &w.roots[i]
		out = append(out, workerSegment{id: root.captured.ID, label: root.captured.Label, projection: &root.projection, total: root.rows, merged: len(w.roots) == 1})
	}
	return out
}

func (w *workerWorkspaceProjection) layout() {
	w.expanded = w.open && (w.mounted || len(w.folders) > 0)
	w.rows = 1
	for _, segment := range w.segments() {
		w.rows += segment.rows()
	}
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
	var ancestors []Ancestor
	row := w.workspaceRow()
	if start == 0 {
		out = append(out, row)
	}
	base := int64(1)
	for _, segment := range w.segments() {
		if len(out) >= limit {
			break
		}
		if start >= base+segment.rows() {
			base += segment.rows()
			continue
		}
		rows, err := segment.projection.frameRows(ctx, max(0, start-base)+segment.hidden(), limit-len(out), segment.total)
		if err != nil {
			return nil, nil, err
		}
		if len(rows) > 0 && len(out) == 0 {
			above, err := segment.projection.Ancestors(ctx, rows[0])
			if err != nil {
				return nil, nil, err
			}
			ancestors = append(ancestors, Ancestor{Address: row.Address, Name: row.Name, Kind: "workspace", End: w.rows})
			for _, ancestor := range above {
				if ancestor.Address.Path == "." {
					if segment.merged {
						continue
					}
					ancestor.Name = segment.label
				}
				if !segment.merged {
					ancestor.Depth++
				}
				ancestor.Index += base - segment.hidden()
				ancestor.End += base - segment.hidden()
				ancestors = append(ancestors, ancestor)
			}
		}
		for i := range rows {
			if segment.merged {
				continue
			}
			rows[i].Depth++
			if rows[i].Address.Path == "." && rows[i].Kind == "directory" {
				rows[i].Name = segment.label
			}
		}
		out = append(out, rows...)
		base += segment.rows()
	}
	return out, ancestors, nil
}

func workerRowAddress(workspaceKey string) Address {
	return Address{WorkspaceKey: workspaceKey, Root: workspaceKey, Path: "."}
}

func (w *workerWorkspaceProjection) locate(ctx context.Context, address Address) (Location, error) {
	if address.Root == w.workspace.WorkspaceKey {
		if address.Path != "." {
			return Location{}, ErrAddress
		}
		return Location{Address: workerRowAddress(address.Root), Visible: true}, nil
	}
	if !slices.ContainsFunc(w.workspace.Roots, func(r workerworkspace.Root) bool { return r.CapturedRootID == address.Root }) &&
		!slices.ContainsFunc(w.roots, func(r workerRootProjection) bool { return r.captured.ID == address.Root }) {
		return Location{}, ErrUnknownRoot
	}
	return w.locateSegment(ctx, address)
}

// locateSegment finds a path in one of the worker's roots. A root that is not
// shown resolves to the worker's row.
func (w *workerWorkspaceProjection) locateSegment(ctx context.Context, address Address) (Location, error) {
	row := workerRowAddress(w.workspace.WorkspaceKey)
	base := int64(1)
	for _, segment := range w.segments() {
		if segment.id != address.Root {
			base += segment.rows()
			continue
		}
		if segment.merged && address.Path == "." {
			return Location{Address: row, Visible: true}, nil
		}
		location, err := segment.projection.Locate(ctx, address.Path)
		if err != nil {
			return Location{}, err
		}
		if segment.merged && location.Address.Path == "." {
			location.Address, location.Index = row, 0
			return location, nil
		}
		location.Index += base - segment.hidden()
		return location, nil
	}
	return Location{Address: row}, nil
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
