package graph

import (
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

// fileSummary is the language-neutral summary of one file, split into exports
// and sites. It says nothing that depends on another file.
type fileSummary struct {
	exports fileExports
	sites   fileSites
}

// Reuse ordinary declaration lowering, masks, import handling and lexical
// lookup. Only the cross-file step waits for the complete inventory.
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
				scope:     d.binds(i, dec.name).scope,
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
