package graph

import (
	"container/list"
	"context"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Keep only the original ordinals and syntax spans needed to rebind IDs
// under a new immutable snapshot. No pointer into the source unit survives.
type point struct {
	index int
	node  Node
}

type summaryDecl struct {
	point
	scope     int
	name      string
	qualified string
	kind      string
	exported  bool
	static    bool
	direct    bool
	params    paramShape
}

type packageExport struct {
	name  string
	index int
}

type goFuncExport struct {
	dir, pkg, name string
	slot           int
}

type reexportEntry struct {
	scope   int
	alias   string
	invalid bool
	module  string
	name    string
}

type invocation struct {
	point
	owner, target int
	deferred      deferredRef
	returned      any
	use           string
}

// fileExports holds the cross-file export payload of one summarized file.
type fileExports struct {
	file File
	// module and modules are empty until inLayout names them.
	module      string
	modules     []string
	recovered   bool
	loss        *loss
	gaps        []SyntaxGap
	hasText     bool
	directProof bool
	root        Node
	py          pythonModule
	modified    []moduleRef
	packages    []packageExport
	goFunctions []goFuncExport
	decls       []summaryDecl
	reexports   []reexportEntry
}

// fileSites holds the call-site payload needed only while binding this file's calls.
type fileSites struct {
	nodes      int
	sites      int
	calls      []invocation
	unresolved []unresolvedSites
}

// unresolvedSites counts the sites this file alone shows to be unresolvable,
// by the reason full analysis gives each.
type unresolvedSites struct {
	reason relation.UnresolvedCallReason
	count  int
}

func (s *fileSites) leave(reason relation.UnresolvedCallReason) {
	for i := range s.unresolved {
		if s.unresolved[i].reason == reason {
			s.unresolved[i].count++
			return
		}
	}
	s.unresolved = append(s.unresolved, unresolvedSites{reason, 1})
}

// fileSummary is the cached language-neutral summary of one file, split into
// exports and sites. It says nothing that depends on another file.
type fileSummary struct {
	// work is the most a statement held at once to build this summary.
	work    int64
	exports fileExports
	sites   fileSites
}

func (m *fileSummary) bytes() int64 {
	n := int64(768 + len(m.exports.file.Path) + len(m.exports.file.Lang) + len(m.exports.file.Digest) + len(m.exports.module) + len(m.exports.root.Kind) + len(m.exports.root.Field))
	n += int64(cap(m.exports.modules)*16+cap(m.exports.modified)*32+cap(m.exports.packages)*24+cap(m.exports.goFunctions)*56+cap(m.exports.decls)*216+cap(m.exports.reexports)*72+cap(m.sites.calls)*328+cap(m.sites.unresolved)*24+cap(m.exports.gaps)*32) + m.exports.loss.bytes()
	for _, mod := range m.exports.modules {
		n += int64(len(mod))
	}
	for _, mod := range m.exports.modified {
		n += int64(len(mod.name))
	}
	for _, p := range m.exports.packages {
		n += int64(len(p.name))
	}
	for _, g := range m.exports.goFunctions {
		n += int64(len(g.dir) + len(g.pkg) + len(g.name))
	}
	for _, d := range m.exports.decls {
		n += int64(len(d.name) + len(d.qualified) + len(d.kind) + cap(d.params.labels)*16 + cap(d.params.literal)*16)
		for _, l := range d.params.labels {
			n += int64(len(l))
		}
		for _, t := range d.params.literal {
			n += int64(len(t))
		}
	}
	for _, r := range m.exports.reexports {
		n += int64(len(r.alias) + len(r.module) + len(r.name))
	}
	for _, c := range m.sites.calls {
		n += int64(len(c.use) + len(c.deferred.runs) + len(c.deferred.lang) + len(c.deferred.module.name) + len(c.deferred.name) + len(c.deferred.dir) + len(c.deferred.pkg) + cap(c.deferred.args.labels)*16 + cap(c.deferred.args.literal)*16)
		for _, l := range c.deferred.args.labels {
			n += int64(len(l))
		}
		for _, t := range c.deferred.args.literal {
			n += int64(len(t))
		}
	}
	return n
}

// Reuse ordinary declaration lowering, masks, import handling and lexical
// lookup. Only the cross-file step waits for the complete inventory.
func summarize(ctx context.Context, u *unit) (*fileSummary, error) {
	m, _, err := summarizeWith(ctx, u, nil)
	return m, err
}

// openCall is a call that its own file leaves open.
type openCall func(d *document, i int, ref callReference)

func summarizeWith(ctx context.Context, u *unit, open openCall) (*fileSummary, *document, error) {
	a := newAnalysis(rows{}, demand{})
	a.origins = a
	a.alone = true
	if err := a.index(ctx, "", u); err != nil {
		return nil, nil, err
	}
	d := a.docs[0]
	var rootNode Node
	if len(d.unit.nodes) > 0 {
		rootNode = d.unit.nodes[0]
		rootNode.Kind = strings.Clone(rootNode.Kind)
		rootNode.Field = strings.Clone(rootNode.Field)
	}
	m := &fileSummary{
		exports: fileExports{
			file:        d.unit.file,
			recovered:   d.unit.malformed,
			loss:        d.unit.loss,
			gaps:        slices.Clone(d.unit.gaps),
			hasText:     len(d.unit.text) > 0,
			directProof: d.directProof,
			root:        rootNode,
		},
		sites: fileSites{nodes: len(d.unit.nodes)},
	}
	slots := make(map[int]int, len(d.definitions))
	for i := range d.unit.nodes {
		if d.unit.fault(i) {
			continue
		}
		d.formImport(i)
		d.loadImport(i)
		d.slots(i)
	}
	if d.unit.file.Lang == "proto" && !d.unit.malformed {
		d.messageImports()
	}
	m.exports.py = d.py
	for _, ref := range d.modifiedModules() {
		ref.name = strings.Clone(ref.name)
		m.exports.modified = append(m.exports.modified, ref)
	}
	if d.unit.file.Lang == "python" {
		d.finalizePythonExports()
	}
	for i, n := range d.unit.nodes {
		if dec, ok := d.decls[i]; ok {
			slots[i] = len(m.exports.decls)
			m.exports.decls = append(m.exports.decls, summaryDecl{
				point:     point{i, n},
				scope:     d.owner[i],
				name:      strings.Clone(dec.name),
				qualified: strings.Clone(dec.qualified),
				kind:      strings.Clone(dec.kind),
				exported:  dec.exported,
				static:    dec.static,
				direct:    dec.direct,
				params:    dec.params,
			})
		}
	}
	pkg, pkgs, goFns := extractDocNamespaces(d)
	if d.unit.file.Lang == "go" && pkg != "" {
		d.packageName = pkg
	}
	for _, p := range pkgs {
		m.exports.packages = append(m.exports.packages, packageExport{name: strings.Clone(p.name), index: p.index})
	}
	for _, g := range goFns {
		if slot, ok := slots[g.index]; ok {
			m.exports.goFunctions = append(m.exports.goFunctions, goFuncExport{
				dir:  strings.Clone(path.Dir(d.unit.file.Path)),
				pkg:  strings.Clone(pkg),
				name: strings.Clone(g.name),
				slot: slot,
			})
		}
	}
	for k, imp := range d.reexports {
		m.exports.reexports = append(m.exports.reexports, reexportEntry{
			scope:   k.scope,
			alias:   strings.Clone(k.name),
			invalid: imp.invalid,
			module:  strings.Clone(imp.module.name),
			name:    strings.Clone(imp.name),
		})
	}
	for i, n := range d.unit.nodes {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !d.callSite(i) {
			continue
		}
		m.sites.sites++
		ref := d.callReference(i)
		options, basis := ref.options, ref.basis
		site := invocation{point: point{i, n}, owner: slots[d.owner[i]], target: -1, deferred: ref.deferred}
		if site.deferred.kind != deferNone {
			site.deferred.lang = strings.Clone(site.deferred.lang)
			site.deferred.module.name = strings.Clone(site.deferred.module.name)
			site.deferred.name = strings.Clone(site.deferred.name)
			site.deferred.dir = strings.Clone(site.deferred.dir)
			site.deferred.pkg = strings.Clone(site.deferred.pkg)
		} else {
			if proven(options, basis) && options[0].file == d.unit.file.Path {
				site.target = slots[options[0].index]
			} else {
				m.sites.leave(classifyUnresolved(len(options), basis))
				if open != nil {
					open(d, i, ref)
				}
				continue
			}
		}
		site.returned, site.use = d.result(i)
		m.sites.calls = append(m.sites.calls, site)
	}
	return m, d, nil
}

func (c *Cache) dropModule(el *list.Element) {
	e := c.compact.Remove(el).(*entry)
	delete(c.modules, e.key)
	c.stats.ModuleEvicted++
	e.drop()
}

func (s *Source) readSummaryHit(ctx context.Context, k key) (*entry, bool, error) {
	if err := validateFile(ctx, s.view, k.file); err != nil {
		return nil, false, err
	}
	c := s.cache
	c.mu.Lock()
	if c.retired[k.root] || c.closed {
		c.mu.Unlock()
		return nil, false, ErrRevoked
	}
	el := c.modules[k]
	if el == nil {
		c.mu.Unlock()
		return nil, false, nil
	}
	c.compact.MoveToFront(el)
	e := el.Value.(*entry)
	if e.module.exports.file.Digest != k.file.Digest || e.module.exports.file.Size != k.file.Size {
		c.mu.Unlock()
		return nil, true, ErrSourceChanged
	}
	e.refs++
	c.stats.ModuleHits++
	c.stats.ModulePinned++
	c.stats.ModulePinnedPeak = max(c.stats.ModulePinnedPeak, c.stats.ModulePinned)
	c.mu.Unlock()
	if err := s.admitSummary(ctx, e); err != nil {
		c.unpin(e)
		return nil, true, err
	}
	return e, true, nil
}

// admitSummary asks this statement's account for what building e takes, so
// which files a statement keeps never depends on when or by whom e was built.
func (s *Source) admitSummary(ctx context.Context, e *entry) error {
	if s.transient == nil {
		return nil
	}
	release, err := s.transient.Reserve(ctx, s.id.RootID, e.module.work)
	if err != nil {
		return err
	}
	release()
	return nil
}

func (s *Source) readSummaryPass(ctx context.Context, k key, pass2 bool) (*entry, error) {
	if e, ok, err := s.readSummaryHit(ctx, k); ok || err != nil {
		return e, err
	}
	c := s.cache
	body, err := c.get(ctx, k, s.parser, s.view, s.transient)
	if err != nil {
		return nil, err
	}
	analysis := demand{"calls": true}.estimate(body.data)
	free, err := c.reserveTransient(ctx, k.root, analysis, s.transient)
	if err != nil {
		c.unpin(body)
		return nil, err
	}
	m, err := summarize(ctx, body.data)
	free()
	scratch := body.data.scratch
	c.unpin(body)
	if err != nil {
		return nil, err
	}
	if m.exports.file.Digest != k.file.Digest || m.exports.file.Size != k.file.Size {
		return nil, ErrSourceChanged
	}
	m.work = max(scratch, analysis)
	nodes, size := m.sites.nodes, m.exports.file.Size
	if nodes < 0 || size < 0 {
		return nil, ErrLimit
	}
	release, err := c.reserve(ctx, k.root, m.bytes(), c.memory.external)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired[k.root] || c.closed {
		release()
		return nil, ErrRevoked
	}
	c.stats.SyntaxVisited += uint64(nodes)
	c.stats.InputBytes += uint64(size)
	c.stats.ModuleMisses++
	if pass2 {
		c.stats.ModuleRebuilds++
	}
	if el := c.modules[k]; el != nil {
		release()
		e := el.Value.(*entry)
		e.refs++
		c.stats.ModulePinned++
		c.stats.ModulePinnedPeak = max(c.stats.ModulePinnedPeak, c.stats.ModulePinned)
		return e, nil
	}
	e := &entry{key: k, module: m, refs: 2, release: release}
	c.modules[k] = c.compact.PushFront(e)
	c.stats.ModulePinned++
	c.stats.ModulePinnedPeak = max(c.stats.ModulePinnedPeak, c.stats.ModulePinned)
	// Leave space in the shared 64 MiB catalog account for declarations
	// and other active roots. Pinned syntax retains its charge until release.
	for c.residentSyntax > 32<<20 && c.lru.Len() > 0 {
		c.drop(c.lru.Back())
	}
	return e, nil
}
