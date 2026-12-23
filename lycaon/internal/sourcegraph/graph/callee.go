package graph

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

var _ relation.CalleeSource = (*Source)(nil)

type pkgDeclEntry struct {
	file File
	decl summaryDecl
}

type calleeProjection struct {
	name     string
	rows     rows
	releases []func()
	refs     int
	released bool
}

func (p *calleeProjection) release() {
	if p == nil || p.released {
		return
	}
	p.released = true
	rollbackSlice(&p.releases, 0)
	p.rows = nil // an answer handed out keeps its own reference
}

type summaryView struct {
	// room is what the statement that built this index had to leave free.
	room         int64
	root         string
	inventory    []File
	partial      bool
	charge       func(context.Context, *[]func(), int64) error
	writes       pythonMutations
	recentCallee *calleeProjection
	liveCallees  map[*calleeProjection]bool
	// collected marks an index built while gathering definition rows, which
	// share its room. projection names the rows kept, charged from built on.
	collected  bool
	projection string
	projected  rows
	built      int
	files      []*exportFile
	byPath     map[string]*exportFile
	modules    map[namespace][]*exportFile
	pkgEntries map[namespace][]pkgDeclEntry
	goFuncs    map[goFunction][]pkgDeclEntry
	omissions  []omission
	visited    int
	layout     sourceLayout
	leftOut    leftOutIndex
	releases   []func()
}

func (v *summaryView) dropProjection() {
	v.projection, v.projected = "", nil
	rollbackSlice(&v.releases, v.built)
}

func (v *summaryView) releaseRecentCallee() {
	if v == nil || v.recentCallee == nil {
		return
	}
	old := v.recentCallee
	v.recentCallee = nil
	if old.refs == 0 {
		delete(v.liveCallees, old)
		old.release()
	}
}

func (v *summaryView) releaseAllCallees() {
	if v == nil {
		return
	}
	if v.recentCallee != nil {
		old := v.recentCallee
		v.recentCallee = nil
		delete(v.liveCallees, old)
		old.release()
	}
	for p := range v.liveCallees {
		delete(v.liveCallees, p)
		p.release()
	}
}

// newSummaryView starts an empty index whose names follow the layout of files.
func (s *Source) newSummaryView(ctx context.Context, files []File, partial bool) *summaryView {
	var visible func(File) bool
	if pv, ok := s.view.(PathVisibility); ok {
		visible = pv.PathVisible
	}
	v := &summaryView{
		room:        relation.Room(ctx),
		root:        fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version),
		inventory:   files,
		partial:     partial,
		charge:      s.chargeTo,
		liveCallees: map[*calleeProjection]bool{},
		byPath:      map[string]*exportFile{},
		modules:     map[namespace][]*exportFile{},
		pkgEntries:  map[namespace][]pkgDeclEntry{},
		goFuncs:     map[goFunction][]pkgDeclEntry{},
		layout:      layoutOf(files),
	}
	v.leftOut.init(partial, visible)
	return v
}

func (s *Source) summaryInventory(ctx context.Context, defs *pass1DefCollector) error {
	if s.compact != nil {
		return nil
	}
	v := s.newSummaryView(ctx, s.inventory, s.partial)
	v.collected = defs != nil
	defer func() {
		if s.compact == nil {
			rollbackSlice(&v.releases, 0)
		}
	}()
	if defs != nil {
		defs.chargeDst = &v.releases
	}
	if err := s.chargeTo(ctx, &v.releases, summaryFileChargeBytes*int64(len(s.inventory))); err != nil {
		return err
	}
	pass1 := pass1Stream{s: s, v: v, files: s.inventory, defs: defs, workers: MaxWorkers}
	if err := pass1.run(ctx); err != nil {
		return err
	}
	visited := v.visited
	if visited < 0 {
		return ErrLimit
	}
	s.cache.mu.Lock()
	s.cache.stats.GraphVisited += uint64(visited)
	s.cache.mu.Unlock()
	v.built = len(v.releases)
	s.compact = v
	return nil
}

// prefixExportIndex returns the whole-inventory export index for prefix
// binding, building it before any other analysis. Returns nil when the whole
// inventory is partial or the index does not fit the budget.
func (s *Source) prefixExportIndex(ctx context.Context) (*summaryView, error) {
	if err := s.list(ctx); err != nil {
		if errors.Is(err, ErrLimit) {
			return nil, nil
		}
		return nil, err
	}
	if s.partial {
		s.dropIndex()
		return nil, nil
	}
	if s.keepIndex(ctx, "prefix") {
		return s.compact, nil
	}
	s.dropSubset()
	s.dropLive()
	if err := s.summaryInventory(ctx, nil); err != nil {
		if errors.Is(err, ErrLimit) {
			return nil, nil
		}
		return nil, err
	}
	return s.compact, nil
}

// LoadCallee accepts only a solver-proven literal equality. For inventories of
// 32 or more files, pass 1 builds the export index and pass 2 binds call sites
// against it without pinning whole summaries.
func (s *Source) LoadCallee(ctx context.Context, tables []string, name string) (relation.Snapshot, error) {
	if len(tables) != 1 || tables[0] != "calls" || name == "" {
		return relation.Snapshot{}, ErrSyntax
	}
	s.mu.Lock()
	parent := ctx
	ctx, err := s.acquisition(ctx)
	if err != nil {
		s.mu.Unlock()
		return relation.Snapshot{}, err
	}
	if err := s.list(ctx); err != nil {
		s.mu.Unlock()
		return relation.Snapshot{}, err
	}
	if !s.canProject(tables) {
		s.mu.Unlock()
		return s.Load(parent, tables)
	}
	defer s.mu.Unlock()
	s.dropSubset()
	s.dropLive()
	return s.project(ctx, tables, name)
}

func (s *Source) canProject(tables []string) bool {
	if s.prefixBind != nil || len(s.inventory) < 32 || len(tables) == 0 {
		return false
	}
	for _, table := range tables {
		if table != "calls" && table != "definitions" {
			return false
		}
	}
	return true
}

func (s *Source) project(ctx context.Context, tables []string, name string) (relation.Snapshot, error) {
	if name != "" {
		if !s.keepIndex(ctx, "callee") {
			if err := s.summaryInventory(ctx, nil); err != nil {
				return relation.Snapshot{}, err
			}
		}
		return s.projectCallee(ctx, name)
	}
	requested := demand{}
	for _, table := range tables {
		requested[table] = true
	}
	which := "definitions"
	if requested["calls"] {
		which = "calls"
		if requested["definitions"] {
			which = "both"
		}
	}
	var defs *pass1DefCollector
	if !s.keepIndex(ctx, which) {
		if requested["definitions"] {
			defs = newPass1DefCollector()
		}
		if err := s.summaryInventory(ctx, defs); err != nil {
			return relation.Snapshot{}, err
		}
	} else if s.compact.projection == which {
		if err := s.valid(ctx); err != nil {
			return relation.Snapshot{}, err
		}
		return s.snapshot(s.compact.projected, true, false), nil
	}
	defer func() {
		switch {
		case s.compact == nil || s.compact.projection == which:
		case defs != nil:
			s.dropIndex()
		default:
			s.compact.dropProjection()
		}
	}()
	var built rows
	if requested["calls"] {
		var err error
		built, err = s.compact.projectPass2(ctx, s, requested, "", &s.compact.releases, defs)
		if err != nil {
			return relation.Snapshot{}, err
		}
	} else {
		// A demand without calls emits definitions in a single pass and has no pass 2.
		a := newAnalysis(rows{}, requested)
		a.rows["definitions"] = nil
		a.files(s.compact.inventory, s.compact.partial)
		for _, gap := range s.compact.omissions {
			a.omit(gap.file, gap.reason)
		}
		defs.flush(s.compact, a)
		a.finish()
		built = a.rows
	}
	if err := s.valid(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	s.compact.projection, s.compact.projected = which, built
	return s.snapshot(built, true, false), nil
}

func (s *Source) projectCallee(ctx context.Context, name string) (relation.Snapshot, error) {
	if p := s.compact.recentCallee; p != nil && p.name == name {
		if err := s.valid(ctx); err != nil {
			return relation.Snapshot{}, err
		}
		return s.calleeSnapshot(p), nil
	}
	if err := ctx.Err(); err != nil {
		return relation.Snapshot{}, err
	}
	s.compact.releaseRecentCallee()
	p := &calleeProjection{name: name}
	defer func() {
		if p != nil {
			p.release()
		}
	}()
	built, err := s.compact.projectPass2(ctx, s, demand{"calls": true}, name, &p.releases, nil)
	if err != nil {
		return relation.Snapshot{}, err
	}
	if err := s.valid(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	p.rows = built
	s.compact.recentCallee = p
	snap := s.calleeSnapshot(p)
	p = nil
	return snap, nil
}

func (s *Source) calleeSnapshot(p *calleeProjection) relation.Snapshot {
	snap := s.snapshot(p.rows, true, false)
	v := s.compact
	snap.Retain = func() func() {
		s.mu.Lock()
		if p.released || s.closed || s.compact != v {
			s.mu.Unlock()
			return func() {}
		}
		p.refs++
		v.liveCallees[p] = true
		s.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if p.released {
					return
				}
				p.refs--
				if p.refs == 0 {
					delete(v.liveCallees, p)
					if v.recentCallee != p {
						p.release()
					}
				}
			})
		}
	}
	return snap
}

func (v *summaryView) projectPass2(ctx context.Context, s *Source, requested demand, callee string, chargeDst *[]func(), defs *pass1DefCollector) (rows, error) {
	a := newAnalysis(rows{}, requested)
	for table := range requested {
		a.rows[table] = nil
	}
	a.files(v.inventory, v.partial)
	for _, gap := range v.omissions {
		a.omit(gap.file, gap.reason)
	}
	a.leftOut = v.leftOut
	a.leftOut.emitted = map[namespace]bool{}

	for _, ef := range v.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		k := key{s.version, ef.file}
		e, err := s.readSummaryPass(ctx, k, v.layout, true)
		if err != nil {
			if errors.Is(err, ErrSourceChanged) {
				a.gap(ef.file, "calls", "source_changed", "parse", nil, nil, nil)
				continue
			}
			if errors.Is(err, ErrLimit) {
				// Pass-2 rebuild refusal excludes only this file's calls; valid
				// pass-1 definitions and exports stay intact.
				a.gap(ef.file, "calls", "resource_limit", "parse", nil, nil, nil)
				continue
			}
			return nil, err
		}
		m := e.module
		if m.exports.file.Digest != ef.file.Digest || m.exports.file.Size != ef.file.Size {
			s.cache.unpin(e)
			a.gap(ef.file, "calls", "source_changed", "parse", nil, nil, nil)
			continue
		}
		if ef.recovered {
			s.cache.unpin(e)
			a.counts[scope{ef.file.Path, "calls"}] = tally{count: int64(ef.nodes)}
			a.gap(ef.file, "calls", "parse_recovery", "parse", nil, nil, nil)
			continue
		}
		err = v.projectFile(ctx, a, requested, callee, chargeDst, &s.callRowsBuilt, defs, m)
		s.cache.unpin(e)
		if err != nil {
			return nil, err
		}
	}
	defs.flush(v, a)
	a.finish()
	return a.rows, nil
}

func (v *summaryView) projectFile(ctx context.Context, a *analysis, requested demand, callee string, chargeDst *[]func(), callRowsBuilt *uint64, defs *pass1DefCollector, m *fileSummary) error {
	chargeMark := len(*chargeDst)
	callMark := len(a.rows["calls"])
	diagMark := len(a.rows["diagnostics"])
	clearRows := func(rel string, mark int) {
		slice := a.rows[rel]
		clear(slice[mark:])
		a.rows[rel] = slice[:mark]
	}
	rollbackFile := func() {
		rollbackSlice(chargeDst, chargeMark)
		clearRows("calls", callMark)
		clearRows("diagnostics", diagMark)
		for rel := range requested {
			delete(a.counts, scope{m.exports.file.Path, rel})
		}
		defs.dropFile(m.exports.file.Path)
		a.omit(m.exports.file, "resource_limit")
	}
	a.counts[scope{m.exports.file.Path, "calls"}] = tally{count: int64(m.sites.nodes)}
	a.unread(m.exports.file, m.exports.gaps)
	prefix := filePrefix(v.root, m.exports.file)
	if m.exports.hasText {
		a.recordScopeFor(m.exports.file, "calls", m.exports.root, nodeID(prefix, 0, m.exports.root), m.exports.directProof)
	}
	var unresolvedByReason map[relation.UnresolvedCallReason]int
	for _, left := range m.sites.unresolved {
		if err := v.charge(ctx, chargeDst, int64(256*left.count)); err != nil {
			if errors.Is(err, ErrLimit) {
				rollbackFile()
				return nil
			}
			return err
		}
		if unresolvedByReason == nil {
			unresolvedByReason = map[relation.UnresolvedCallReason]int{}
		}
		unresolvedByReason[left.reason] += left.count
	}
	var leftOutSets []namespace
	noteLeftOut := func(lang, set string) {
		leftOutSets = append(leftOutSets, namespace{lang, set})
	}
	for _, site := range m.sites.calls {
		var target decl
		var options []decl
		var resolved bool
		var basis relation.UnresolvedCallReason
		if site.target >= 0 {
			d := m.exports.decls[site.target]
			target = v.declFrom(m.exports.file, d)
			options = []decl{target}
			resolved = target.kind == "function"
		} else if site.deferred.kind != deferNone {
			opts, b := bindDeferred(v, noteLeftOut, m.exports.module, site.deferred)
			options, basis = opts, b
			if len(options) == 1 && options[0].kind == "function" {
				target = options[0]
				resolved = true
			}
		}
		if !resolved {
			if err := v.charge(ctx, chargeDst, 256); err != nil {
				if errors.Is(err, ErrLimit) {
					rollbackFile()
					return nil
				}
				return err
			}
			if unresolvedByReason == nil {
				unresolvedByReason = map[relation.UnresolvedCallReason]int{}
			}
			unresolvedByReason[classifyUnresolved(len(options), basis)]++
			continue
		}
		n := site.node
		id := nodeID(prefix, site.index, n)
		if site.returned == nil {
			if err := v.charge(ctx, chargeDst, 256); err != nil {
				if errors.Is(err, ErrLimit) {
					rollbackFile()
					return nil
				}
				return err
			}
			a.gap(m.exports.file, "calls", "unknown_result_use", "resolution", int64(n.Line), int64(n.Column), id)
		}
		if callee != "" && target.qualified != callee {
			continue
		}
		if err := v.charge(ctx, chargeDst, 1024); err != nil {
			if errors.Is(err, ErrLimit) {
				rollbackFile()
				return nil
			}
			return err
		}
		owner := m.exports.decls[site.owner]
		a.emit("calls", owner.qualified, target.qualified, m.exports.file.Path, int64(n.Line), site.returned, id, nodeID(prefix, owner.index, owner.node), target.id, int64(n.Column), site.use, m.exports.file.Lang)
		*callRowsBuilt++
	}
	if len(leftOutSets) > 0 {
		if err := v.charge(ctx, chargeDst, int64(256*len(leftOutSets))); err != nil {
			if errors.Is(err, ErrLimit) {
				rollbackFile()
				return nil
			}
			return err
		}
		for _, ns := range leftOutSets {
			a.noteLeftOut(ns.lang, ns.name)
		}
	}
	// One row per unresolved site keeps the unresolved count and exact reason
	// without retaining sites.
	for _, reason := range slices.Sorted(maps.Keys(unresolvedByReason)) {
		for range unresolvedByReason[reason] {
			a.gap(m.exports.file, "calls", string(reason), "resolution", nil, nil, nil)
		}
	}
	return nil
}
