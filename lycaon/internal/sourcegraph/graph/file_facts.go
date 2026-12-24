package graph

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
)

// FactsVersion changes when the facts of an unchanged file change.
const FactsVersion = "2"

// FileFacts is what one file says by itself, in the form that is stored.
func FileFacts(ctx context.Context, f File, src []byte, syn Syntax) (*filefacts.File, error) {
	u, err := compact(f, src, syn)
	if err != nil {
		return nil, err
	}
	var open []filefacts.Site
	m, d, err := summarizeWith(ctx, u, func(d *document, i int, ref callReference) {
		site := d.siteFacts(i, ref.target)
		site.Target, site.Reason = -1, string(ref.basis)
		// One more than can be compared shows that there are too many.
		for _, dec := range ref.options[:min(len(ref.options), MaxCandidates+1)] {
			site.Options = append(site.Options, dec.index)
		}
		open = append(open, site)
	})
	if err != nil {
		return nil, err
	}
	out := &filefacts.File{
		Path: f.Path, Lang: f.Lang, Size: f.Size,
		Nodes: m.sites.nodes, Python: uint8(m.exports.py), Broken: m.exports.recovered, HasText: m.exports.hasText, DirectProof: m.exports.directProof, DirectImports: d.directImports,
	}
	if m.exports.recovered && m.exports.loss != nil {
		out.Lost, out.LostImports = slices.Sorted(maps.Keys(m.exports.loss.words)), m.exports.loss.imports
		out.Header, _ = HeaderPackage(f.Lang, src, syn)
	}
	for _, gap := range m.exports.gaps {
		out.Gaps = append(out.Gaps, filefacts.Gap{Reason: gap.Reason, Line: gap.Line, Column: gap.Column})
	}
	slots := make(map[int]int, len(m.exports.decls))
	for slot, dec := range m.exports.decls {
		slots[dec.index] = slot
		out.Decls = append(out.Decls, filefacts.Decl{
			Node: nodeFacts(dec.index, dec.node), Scope: dec.scope, Name: dec.name, Qualified: dec.qualified, Kind: dec.kind,
			Exported: dec.exported, Static: dec.static, Direct: dec.direct,
			Shape: shapeFacts(dec.params),
		})
	}
	for _, call := range m.sites.calls {
		site := d.siteFacts(call.index, d.readReference(call.index).target)
		site.Target = call.target
		if ref := call.deferred; ref.kind != deferNone {
			site.Reference = &filefacts.Reference{
				Kind: uint8(ref.kind), Runs: ref.runs, Name: ref.name, Package: ref.pkg, Module: ref.module.facts(), Relative: ref.relative,
				Arguments: shapeFacts(paramShape{count: ref.args.count, labels: ref.args.labels, literal: ref.args.literal, exact: ref.args.exact}),
			}
		}
		out.Sites = append(out.Sites, site)
	}
	out.Sites = append(out.Sites, open...)
	slices.SortFunc(out.Sites, func(a, b filefacts.Site) int { return cmp.Compare(a.Index, b.Index) })
	for i := range out.Sites {
		site := &out.Sites[i]
		site.Owner = slots[d.owner[site.Index]]
		for k, index := range site.Options {
			site.Options[k] = slots[index]
		}
	}
	for _, imp := range d.bound {
		out.Imports = append(out.Imports, filefacts.Import{Node: nodeFacts(imp.node, u.nodes[imp.node]), Module: imp.module.facts(), Name: imp.name, Alias: imp.alias, Invalid: imp.invalid, Local: imp.local, Problem: imp.problem})
	}
	for _, r := range m.exports.reexports {
		out.Forwards = append(out.Forwards, filefacts.Forward{Scope: r.scope, Alias: r.alias, Module: r.module, Name: r.name, Invalid: r.invalid})
	}
	slices.SortFunc(out.Forwards, func(a, b filefacts.Forward) int {
		return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.Alias, b.Alias))
	})
	for _, p := range m.exports.packages {
		if slot, ok := slots[p.index]; ok {
			out.Packages = append(out.Packages, filefacts.Package{Name: p.name, Decl: slot})
		}
	}
	for _, g := range m.exports.goFunctions {
		out.GoFunctions = append(out.GoFunctions, filefacts.GoFunction{Name: g.name, Package: g.pkg, Decl: g.slot})
	}
	for _, ref := range m.exports.modified {
		out.Changed = append(out.Changed, ref.facts())
	}
	slices.SortFunc(out.Changed, func(a, b filefacts.Module) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func nodeFacts(i int, n Node) filefacts.Node {
	return filefacts.Node{Index: i, Parent: n.Parent, Start: n.Start, End: n.End, Line: n.Line, Column: n.Column, Kind: n.Kind}
}

func shapeFacts(p paramShape) filefacts.Shape {
	out := filefacts.Shape{Count: p.count, Optional: int(p.optional), Exact: p.exact}
	if len(p.labels) > 0 {
		out.Labels = p.labels
	}
	if len(p.literal) > 0 {
		out.Literal = p.literal
	}
	return out
}

func (m moduleRef) facts() filefacts.Module {
	return filefacts.Module{Name: m.name, From: uint8(m.from), Own: m.own}
}

// siteFacts is what is known of a call before it is bound.
func (d *document) siteFacts(i int, target string) filefacts.Site {
	u := d.unit
	site := filefacts.Site{Node: nodeFacts(i, u.nodes[i]), Spelling: target, WordLine: u.nodes[i].Line}
	if word := u.calledNode(i); word != i {
		site.WordLine = u.nodes[word].Line
		site.Word = u.name(word)
		// The dots, colons and slashes of a command are part of its one name.
		if !has("bash powershell", u.file.Lang) {
			site.Word = lastSegment(site.Word)
		}
	}
	returned, use := d.result(i)
	site.Use = use
	if value, ok := returned.(int64); ok {
		yes := value == 1
		site.Returned = &yes
	}
	return site
}
