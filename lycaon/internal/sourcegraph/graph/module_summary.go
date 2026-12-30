package graph

import (
	"container/list"
	"context"
	"strings"
)

// Keep only the original ordinals and syntax spans needed to rebind IDs
// under a new immutable snapshot. No pointer into the source unit survives.
type point struct {
	index int
	node  Node
}
type namedPoint struct {
	point
	name, qualified, kind string
	top                   bool
}
type externalName struct{ module, name string }
type invocation struct {
	point
	enclosing, target int
	external          pythonExternal
	returned          any
	use               string
}
type moduleSummary struct {
	modified   []string
	py         pythonModule
	sites      int
	file       File
	module     string
	nodes      int
	need       int64
	defs       []namedPoint
	calls      []invocation
	unresolved int
	recovered  bool
}

func (m *moduleSummary) bytes() int64 {
	n := int64(768 + len(m.file.Path) + len(m.module) + cap(m.defs)*192 + cap(m.calls)*216)
	n += int64(cap(m.modified) * 16)
	for _, module := range m.modified {
		n += int64(len(module))
	}
	for _, d := range m.defs {
		n += int64(len(d.name) + len(d.qualified) + len(d.kind))
	}
	for _, c := range m.calls {
		n += int64(len(c.external.target.module) + len(c.external.target.name) + len(c.external.relativeBase))
	}
	return n
}

// Reuse ordinary declaration lowering, masks, import handling and lexical
// lookup. Only the cross-module step waits for the complete inventory.
func summarize(ctx context.Context, u *unit, mi moduleIndex) (*moduleSummary, error) {
	a := newAnalysis(rows{}, demand{})
	a.moduleIndex = mi
	if err := a.index(ctx, "", u); err != nil {
		return nil, err
	}
	d := a.docs[0]
	m := &moduleSummary{file: d.unit.file, module: d.module, nodes: len(d.unit.nodes), recovered: d.unit.malformed}
	slots := make(map[int]int, len(d.definitions))
	for i, n := range d.unit.nodes {
		if b, ok := d.definitions[i]; ok {
			slots[i] = len(m.defs)
			m.defs = append(m.defs, namedPoint{point{i, n}, strings.Clone(b.name), strings.Clone(b.qualified), strings.Clone(b.kind), i != 0 && d.enclosing[i] == 0})
		}
		if !d.unit.malformed {
			d.loadImport(i)
			d.slots(i)
		}
	}
	m.py = d.py
	m.modified = d.modifiedModules()
	for i, b := range m.defs {
		if b.top && !d.definitions[b.index].exported() {
			m.defs[i].top = false
		}
	}
	if d.unit.malformed {
		return m, nil
	}
	for i, n := range d.unit.nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !d.callSite(i) {
			continue
		}
		m.sites++
		site := invocation{point: point{i, n}, enclosing: slots[d.enclosing[i]], target: -1}
		options, _ := d.lookup(i, d.unit.target(i), &site.external)
		if site.external.target.module != "" && site.external.target.name != "" {
			site.external.target.module = strings.Clone(site.external.target.module)
			site.external.target.name = strings.Clone(site.external.target.name)
			site.external.relativeBase = strings.Clone(site.external.relativeBase)
		} else if len(options) == 1 && options[0].kind == "function" && options[0].doc == d {
			site.target = slots[options[0].index]
		} else {
			m.unresolved++
			continue
		}
		site.returned, site.use = d.result(i)
		m.calls = append(m.calls, site)
	}
	return m, nil
}

func (c *Cache) dropModule(el *list.Element) {
	e := c.compact.Remove(el).(*entry)
	delete(c.modules, summaryKey{e.key, e.module.module})
	c.stats.ModuleEvicted++
	e.drop()
}

func (s *Source) readSummary(ctx context.Context, k key, mi moduleIndex) (*entry, error) {
	c := s.cache
	sk := summaryKey{k, mi.knownModuleNames(k.file)[0]}
	c.mu.Lock()
	if c.retired[k.root] || c.closed {
		c.mu.Unlock()
		return nil, ErrRevoked
	}
	if el := c.modules[sk]; el != nil {
		c.compact.MoveToFront(el)
		e := el.Value.(*entry)
		e.refs++
		c.stats.ModuleHits++
		c.mu.Unlock()
		if err := c.admitResident(ctx, k.root, e.module.need, s.transient); err != nil {
			c.unpin(e)
			return nil, err
		}
		return e, nil
	}
	c.mu.Unlock()
	body, err := c.get(ctx, k, s.parser, s.view, s.transient)
	if err != nil {
		return nil, err
	}
	defer c.unpin(body)
	summaryNeed := demand{"calls": true}.estimate(body.data)
	free, err := c.reserveTransient(ctx, k.root, summaryNeed, s.transient)
	if err != nil {
		return nil, err
	}
	defer free()
	m, err := summarize(ctx, body.data, mi)
	if err != nil {
		return nil, err
	}
	m.need = max(body.data.scratch, summaryNeed)
	nodes, size := m.nodes, m.file.Size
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
	if el := c.modules[sk]; el != nil {
		release()
		e := el.Value.(*entry)
		e.refs++
		return e, nil
	}
	e := &entry{key: k, module: m, refs: 2, release: release}
	c.modules[sk] = c.compact.PushFront(e)
	// Leave space in the shared 64 MiB catalog account for declarations
	// and other active roots. Pinned syntax retains its charge until release.
	for c.residentSyntax > 32<<20 && c.lru.Len() > 0 {
		c.drop(c.lru.Back())
	}
	return e, nil
}
