package sourcetree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

type Frame struct {
	pagedview.Frame[Row, Address]
	Ancestors              []Ancestor
	ResolvedAnchor         Address
	Target                 *int64
	Prefix, RetainedPrefix *FramePrefix
	// Sections lists the ordered section boundaries for this frame's revision.
	Sections []Section
}
type FrameRequest struct {
	Offset int64
	Limit  int
	Anchor *Address
	Before int
	Retain []FramePrefix
}
type rootProjection struct {
	root           Root
	projection     Projection
	rows           int64
	releaseReview  func()
	reviewRevision string
}

// Each root is read at one retained generation.
type snapshot struct {
	revision      pagedview.Revision
	roots         []rootProjection
	workers       []workerWorkspaceProjection
	complete      bool
	releaseReview func()
}

type workerSnapInput struct {
	ws      WorkerWorkspace
	open    bool
	mounted bool
	roots   []mountedWorkerRoot
	marks   *workerworkspace.ChangeMarks
}

func (v *View) snapshot(ctx context.Context) (*snapshot, error) {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return nil, pagedview.ErrExpired
	}
	rules := v.rules.Clone()
	review := v.review
	frame := &snapshot{revision: pagedview.Revision{Intent: v.revision}, complete: true}
	if review != nil {
		frame.releaseReview = review.retain()
	}

	rootOrder := v.rootOrder
	workerOrder := append([]WorkerWorkspace(nil), v.workerOrder...)
	workerInputs := make([]workerSnapInput, 0, len(workerOrder))
	for _, ws := range workerOrder {
		in := workerSnapInput{ws: ws, open: rules.At(workerRowAddress(ws.WorkspaceKey)).Open}
		if ws.State == workerworkspace.StateReady && in.open {
			if mount := v.workerMounts[ws.WorkspaceKey]; mount != nil {
				in.mounted = true
				in.roots = append([]mountedWorkerRoot(nil), mount.roots...)
				in.marks = mount.marks
				if mount.incarnation != "" {
					in.ws.Incarnation = mount.incarnation
				}
			}
		}
		workerInputs = append(workerInputs, in)
	}
	v.mu.Unlock()
	var identity strings.Builder
	identity.WriteString(frame.revision.Intent)
	roots := append([]Root(nil), rootOrder...)
	// Acquire bounded root pools in one order across views before restoring display order.
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].Path == roots[j].Path {
			return roots[i].ID < roots[j].ID
		}
		return roots[i].Path < roots[j].Path
	})
	open := func(ctx context.Context, root Root) (*sourcecatalog.Navigation, error) {
		return v.openPreparedNavigation(ctx, root.Root, &rules)
	}

	for _, root := range roots {
		prepared := rootProjection{root: root, projection: Projection{Root: root.ID, Rules: &rules}}
		if review != nil && review.hasFacts(root.ID) {
			navigation, err := open(ctx, root)
			if err != nil {
				frame.Close()
				return nil, err
			}
			basis := Projection{Root: root.ID, Rules: &rules, Navigation: navigation}
			prepared.reviewRevision, err = basis.revision(ctx)
			if err != nil {
				_ = navigation.Close()
				frame.Close()
				return nil, err
			}
			pin, err := navigation.Retain()
			_ = navigation.Close()
			if err != nil {
				frame.Close()
				return nil, err
			}
			source := reviewSource{root: root.ID, rules: &rules, revision: prepared.reviewRevision, pin: pin, open: func(ctx context.Context) (*sourcecatalog.Navigation, error) {
				return pin.OpenNavigation(ctx)
			}}
			var errBuild error
			//nolint:contextcheck // Shared preparation follows the view lifetime, independently of this frame.
			prepared.projection.Review, prepared.releaseReview, errBuild = review.projection(v.ctx, source, frame.revision.Intent, v.notify)
			if errBuild != nil {
				frame.Close()
				return nil, errBuild
			}
		}
		frame.roots = append(frame.roots, prepared)
	}
	for i := range frame.roots {
		root := &frame.roots[i]
		navigation, err := open(ctx, root.root)
		if err != nil {
			frame.Close()
			return nil, err
		}
		root.projection.Navigation = navigation
		projectionRevision, err := root.projection.revision(ctx)
		if err != nil {
			frame.Close()
			return nil, err
		}
		if root.projection.Review != nil && projectionRevision != root.reviewRevision {
			frame.Close()
			return nil, pagedview.ErrRevision
		}
		root.rows, err = root.projection.Count(ctx)
		if err != nil {
			frame.Close()
			return nil, err
		}
		pending, err := root.projection.unresolved(ctx, ".")
		if err != nil {
			frame.Close()
			return nil, err
		}
		frame.complete = frame.complete && pending == 0
		identity.WriteByte(0)
		identity.WriteString(root.root.ID)
		identity.WriteByte(0)
		identity.WriteString(root.root.Worker)
		identity.WriteByte(0)
		identity.WriteString(projectionRevision)
	}
	positions := make(map[string]int, len(rootOrder))
	for i, root := range rootOrder {
		positions[root.ID] = i
	}
	sort.Slice(frame.roots, func(i, j int) bool { return positions[frame.roots[i].root.ID] < positions[frame.roots[j].root.ID] })

	if err := v.snapshotWorkerWorkspaces(ctx, frame, &rules, workerInputs, &identity); err != nil {
		frame.Close()
		return nil, err
	}
	frame.nestWorkerFolders()

	digest := sha256.Sum256([]byte(identity.String()))
	frame.revision.Projection = hex.EncodeToString(digest[:])

	return frame, nil
}

func (v *View) snapshotWorkerWorkspaces(ctx context.Context, frame *snapshot, rules *Rules, workerInputs []workerSnapInput, identity *strings.Builder) error {
	for _, wi := range workerInputs {
		wp := workerWorkspaceProjection{
			workspace: wi.ws,
			open:      wi.open,
			mounted:   wi.mounted,
			marks:     wi.marks,
		}
		identity.WriteByte(0)
		identity.WriteString("w:")
		identity.WriteString(wi.ws.WorkspaceKey)
		identity.WriteByte(':')
		identity.WriteString(string(wi.ws.State))
		identity.WriteByte(':')
		identity.WriteString(wi.ws.Incarnation)
		identity.WriteByte(':')
		identity.WriteString(workerMarksRevision(wi.marks))

		if wi.mounted && len(wi.roots) > 0 {
			singleRoot := len(wi.roots) == 1
			sortedRoots := append([]mountedWorkerRoot(nil), wi.roots...)
			sortMountedRoots(sortedRoots)
			bySurrogate := make(map[string]workerRootProjection, len(sortedRoots))
			closeSurrogates := func() {
				for _, rp := range bySurrogate {
					if rp.projection.Navigation != nil {
						_ = rp.projection.Navigation.Close()
					}
				}
			}
			for _, mr := range sortedRoots {
				nav, err := v.openPreparedNavigationForWorker(ctx, mr.surrogate, wi.ws.WorkspaceKey, mr.captured.ID, singleRoot, rules)
				if err != nil {
					closeSurrogates()
					return err
				}
				proj := Projection{
					WorkspaceKey:    wi.ws.WorkspaceKey,
					Root:            mr.captured.ID,
					RootOpenDefault: singleRoot,
					Navigation:      nav,
					Rules:           rules,
					ChangeMarks:     wi.marks,
				}
				projRev, err := proj.revision(ctx)
				if err != nil {
					_ = nav.Close()
					closeSurrogates()
					return err
				}
				count, err := proj.Count(ctx)
				if err != nil {
					_ = nav.Close()
					closeSurrogates()
					return err
				}
				pending, err := proj.unresolved(ctx, ".")
				if err != nil {
					_ = nav.Close()
					closeSurrogates()
					return err
				}
				frame.complete = frame.complete && pending == 0
				identity.WriteByte(0)
				identity.WriteString(mr.captured.ID)
				identity.WriteByte(0)
				identity.WriteString(projRev)
				bySurrogate[mr.surrogate.ID] = workerRootProjection{
					captured:   mr.captured,
					surrogate:  mr.surrogate,
					projection: proj,
					rows:       count,
				}
			}
			// Restore captured root display order.
			for _, mr := range wi.roots {
				wp.roots = append(wp.roots, bySurrogate[mr.surrogate.ID])
			}
		}
		frame.workers = append(frame.workers, wp)
	}
	return nil
}

// nestWorkerFolders moves each worker's own folders from the top level to its
// row. A folder whose worker the view no longer shows has no row.
func (s *snapshot) nestWorkerFolders() {
	top := make([]rootProjection, 0, len(s.roots))
	for i := range s.roots {
		root := s.roots[i]
		if root.root.Worker == "" {
			top = append(top, root)
			continue
		}
		at := slices.IndexFunc(s.workers, func(w workerWorkspaceProjection) bool { return w.workspace.WorkspaceKey == root.root.Worker })
		if at < 0 {
			root.close()
			continue
		}
		s.workers[at].folders = append(s.workers[at].folders, root)
	}
	s.roots = top
	for i := range s.workers {
		s.workers[i].layout()
	}
}

// folderRoots yields every root outside a worker's copy of the project.
func (s *snapshot) folderRoots(yield func(*rootProjection) bool) {
	for i := range s.roots {
		if !yield(&s.roots[i]) {
			return
		}
	}
	for i := range s.workers {
		for j := range s.workers[i].folders {
			if !yield(&s.workers[i].folders[j]) {
				return
			}
		}
	}
}

func (r *rootProjection) close() {
	if r.projection.Navigation != nil {
		_ = r.projection.Navigation.Close()
	}
	if r.releaseReview != nil {
		r.releaseReview()
	}
}

func (s *snapshot) Close() {
	if s.releaseReview != nil {
		defer s.releaseReview()
	}
	for root := range s.folderRoots {
		root.close()
	}
	for _, w := range s.workers {
		for _, rp := range w.roots {
			if rp.projection.Navigation != nil {
				_ = rp.projection.Navigation.Close()
			}
		}
	}
}
func (s *snapshot) sections() []Section {
	sections := make([]Section, 0, 3)
	var offset int64
	hasProject := false
	hasOutside := false
	for _, root := range s.roots {
		if !root.root.OnDemand {
			if !hasProject && root.rows > 0 {
				sections = append(sections, Section{Kind: SectionProject, Start: offset})
				hasProject = true
			}
		} else {
			if !hasOutside && root.rows > 0 {
				sections = append(sections, Section{Kind: SectionOutside, Start: offset})
				hasOutside = true
			}
		}
		offset += root.rows
	}
	if len(s.workers) > 0 {
		sections = append(sections, Section{Kind: SectionWorkers, Start: offset})
	}
	return sections
}

func (s *snapshot) total() int64 {
	var total int64
	for _, root := range s.roots {
		total += root.rows
	}
	for _, w := range s.workers {
		total += w.rows
	}
	return total
}
func (s *snapshot) locate(ctx context.Context, address Address) (Location, error) {
	if !validAddress(address) {
		return Location{}, ErrAddress
	}
	offset := int64(0)
	if isWorkspaceAddress(address) {
		for _, root := range s.roots {
			offset += root.rows
		}
		for i := range s.workers {
			w := &s.workers[i]
			if w.workspace.WorkspaceKey == address.WorkspaceKey {
				loc, err := w.locate(ctx, address)
				loc.Index += offset
				return loc, err
			}
			offset += w.rows
		}
		return Location{}, ErrUnknownRoot
	}
	for _, root := range s.roots {
		if root.root.ID == address.Root {
			location, err := root.projection.Locate(ctx, address.Path)
			location.Index += offset
			return location, err
		}
		offset += root.rows
	}
	for i := range s.workers {
		w := &s.workers[i]
		if slices.ContainsFunc(w.folders, func(folder rootProjection) bool { return folder.root.ID == address.Root }) {
			location, err := w.locateSegment(ctx, address)
			location.Index += offset
			return location, err
		}
		offset += w.rows
	}
	return Location{}, ErrUnknownRoot
}

func (snapshot *snapshot) frame(ctx context.Context, request FrameRequest) (Frame, error) {
	var err error
	offset := request.Offset
	before := request.Before
	var resolved Address
	var targetIndex *int64
	if request.Anchor != nil {
		location, err := snapshot.locate(ctx, *request.Anchor)
		if err != nil {
			return Frame{}, err
		}
		target, err := pagedview.AnchorOffset(location.Index, request.Offset, snapshot.total(), 0, true)
		if err != nil {
			return Frame{}, err
		}
		targetIndex = &target
		offset = max(0, target-int64(before))
		resolved = location.Address
	}
	if offset > snapshot.total() {
		return Frame{}, pagedview.ErrRange
	}
	frame := Frame{Frame: pagedview.Frame[Row, Address]{Revision: snapshot.revision, Extent: pagedview.Extent{Rows: snapshot.total(), Complete: snapshot.complete}, Span: pagedview.Span{Start: offset}, Rows: []Row{}}}
	frame.ResolvedAnchor, frame.Target = resolved, targetIndex
	frame.Sections = snapshot.sections()
	base := int64(0)
	for _, root := range snapshot.roots {
		if offset >= base+root.rows {
			base += root.rows
			continue
		}
		start := max(0, offset-base)
		rows, err := root.projection.frameRows(ctx, start, request.Limit-len(frame.Rows), root.rows)
		if err != nil {
			return Frame{}, err
		}
		if len(rows) > 0 && len(frame.Rows) == 0 {
			frame.Anchor = rows[0].Address
			frame.Ancestors, err = root.projection.Ancestors(ctx, rows[0])
			if err != nil {
				return Frame{}, err
			}
			for i := range frame.Ancestors {
				ancestor := &frame.Ancestors[i]
				ancestor.Index += base
				ancestor.End += base
				if ancestor.Address.Path == "." {
					ancestor.Name = root.root.Label
				}
			}
		}
		for i := range rows {
			if rows[i].Address.Path == "." && rows[i].Kind == "directory" {
				rows[i].Name = root.root.Label
			}
		}
		frame.Rows = append(frame.Rows, rows...)
		if len(frame.Rows) >= request.Limit {
			break
		}
		base += root.rows
	}
	if len(frame.Rows) < request.Limit {
		for i := range snapshot.workers {
			w := &snapshot.workers[i]
			if offset >= base+w.rows {
				base += w.rows
				continue
			}
			start := max(0, offset-base)
			rows, ancestors, err := w.frameRows(ctx, start, request.Limit-len(frame.Rows))
			if err != nil {
				return Frame{}, err
			}
			if len(rows) > 0 && len(frame.Rows) == 0 {
				frame.Anchor = rows[0].Address
				for j := range ancestors {
					ancestors[j].Index += base
					ancestors[j].End += base
				}
				frame.Ancestors = ancestors
			}
			frame.Rows = append(frame.Rows, rows...)
			if len(frame.Rows) >= request.Limit {
				break
			}
			base += w.rows
		}
	}
	frame.Span.End = offset + int64(len(frame.Rows))
	err = snapshot.retainFrame(ctx, &frame, request.Retain)
	return frame, err
}

func (v *View) Revision(ctx context.Context) (pagedview.Revision, pagedview.Extent, error) {
	presentation, err := v.Capture(ctx)
	if err != nil {
		return pagedview.Revision{}, pagedview.Extent{}, err
	}
	defer presentation.Close()
	revision, extent := presentation.Revision()
	return revision, extent, nil
}

// ObserveRevision reports the current revision or failure without starting or
// consuming a preparation attempt.
func (v *View) ObserveRevision(ctx context.Context) (pagedview.Revision, pagedview.Extent, error) {
	presentation, err := v.capture(ctx, false)
	if err != nil {
		return pagedview.Revision{}, pagedview.Extent{}, err
	}
	defer presentation.Close()
	revision, extent := presentation.Revision()
	return revision, extent, nil
}
