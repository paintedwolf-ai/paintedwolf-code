package graph

import (
	"context"
	"maps"
	"slices"
	"strconv"
)

// DeclarationReader returns exact declarations for an already pinned syntax
// entry. The key includes authorization, parser generation and byte digest.
// Names and lines alone cannot supply a node identity or prove completeness.
type DeclarationReader struct {
	cache                     *Cache
	root, visibility, version string
}

func (s *Source) declarationReader() DeclarationReader {
	return DeclarationReader{s.cache, s.id.RootID, s.id.Visibility, s.version}
}

type declarationSummary struct {
	directProof   bool
	directImports bool
	// module is the module name the qualified names were built under.
	module string
	items  []declaration
}

type declaration struct {
	index                 int
	name, qualified, kind string
}

func (r DeclarationReader) declarations(e *entry, file File, module string) *declarationSummary {
	if e.key != (key{r.root, r.visibility, r.version, file}) {
		return nil
	}
	c := r.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.summary == nil || e.summary.module != module {
		return nil
	}
	c.stats.DeclarationHits++
	return e.summary
}

// Attach the compact declaration projection to the syntax lease. A cache
// miss, parse recovery or failed optional admission always uses full lowering.
func (c *Cache) remember(ctx context.Context, e *entry, d *document) {
	if d.unit.malformed || len(d.unit.gaps) != 0 || len(d.definitions) == 0 {
		return
	}
	c.mu.Lock()
	active := e.summary == nil && c.byKey[e.key] != nil
	c.mu.Unlock()
	if !active {
		return
	}
	size := int64(128 + len(d.definitions)*72)
	for _, v := range d.definitions {
		size += int64(len(v.name) + len(v.kind) + len(v.qualified))
	}
	release, err := c.memory.reserve(ctx, e.key.root, size, c.memory.external)
	if err != nil {
		return
	}
	items := make([]declaration, 0, len(d.definitions))
	for _, i := range slices.Sorted(maps.Keys(d.definitions)) {
		b := d.definitions[i]
		items = append(items, declaration{i, b.name, b.qualified, b.kind})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.byKey[e.key]; el == nil || el.Value != e || e.summary != nil {
		release()
		return
	}
	free := e.release
	e.release = func() { release(); free() }
	e.summary = &declarationSummary{d.directProof, d.directImports, d.module, items}
}

// The digest and preorder ordinals identify a node and its enclosing node
// inside one exact syntax projection. Rebind IDs to each new generation.
func nodeID(prefix string, i int, v Node) string {
	return fingerprint(prefix, strconv.Itoa(i), strconv.Itoa(v.Parent), v.Kind, strconv.Itoa(v.Start), strconv.Itoa(v.End))
}
func filePrefix(root string, f File) string {
	return fingerprint(root, f.Path, f.Digest, f.Lang, "v1")
}

func (a *analysis) projectDeclarations(root string, u *unit, summary *declarationSummary) {
	prefix := filePrefix(root, u.file)
	a.docs = append(a.docs, &document{unit: u})
	a.counts[scope{u.file.Path, "definitions"}] = tally{count: int64(len(u.nodes))}
	if len(u.text) > 0 {
		a.recordScope(u.file, u.nodes[0], nodeID(prefix, 0, u.nodes[0]), summary.directProof, summary.directImports)
	}
	for _, v := range summary.items {
		n := u.nodes[v.index]
		a.definition(nodeID(prefix, v.index, n), v.name, v.qualified, v.kind, u.file, n)
	}
}

// anonymousName starts the name that a function without one is listed by.
const anonymousName = "<anonymous@"

func (a *analysis) definition(id, name, qualified, kind string, f File, n Node) {
	a.emit("definitions", id, name, qualified, kind, f.Path, int64(n.Line), int64(n.Column), f.Lang)
}
