package graph

import (
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type deferredKind uint8

const (
	deferNone deferredKind = iota
	deferImport
	deferGoPackage
	deferGoImport
	deferPythonChild
	deferModulePath
	deferNamed
)

// argShape captures the call-site argument facts needed to narrow candidates
// without retaining the caller's syntax tree.
type argShape struct {
	count   int
	labels  []string
	literal []string
	exact   bool
}

// deferredRef records a cross-file call site whose resolution waits until the
// full inventory's exports are known.
type deferredRef struct {
	kind     deferredKind
	runs     string
	lang     string
	module   string
	name     string
	dir      string
	pkg      string
	relative bool
	// written marks a path that the call spells out, without an import.
	written bool
	args    argShape
}

func (u *unit) argShape(args []int) argShape {
	shape := argShape{count: len(args)}
	switch u.file.Lang {
	case "swift":
		if len(args) > 0 {
			shape.labels = make([]string, len(args))
			for pos, a := range args {
				shape.labels[pos] = strings.Clone(u.name(u.field(a, "name")))
			}
		}
	case "cpp":
		if len(args) > 0 {
			types := make([]string, len(args))
			ok := true
			for pos, i := range args {
				if u.nodes[i].Kind != "number_literal" {
					ok = false
					break
				}
				literal := u.raw(i)
				if _, err := strconv.ParseInt(literal, 10, 32); err == nil {
					types[pos] = "int"
					continue
				}
				if _, err := strconv.ParseFloat(literal, 64); err == nil && strings.Contains(literal, ".") {
					types[pos] = "double"
					continue
				}
				ok = false
				break
			}
			if ok {
				shape.literal = types
				shape.exact = true
			}
		}
	}
	return shape
}

func narrowDecls(lang string, options []decl, args argShape) []decl {
	if len(options) == 0 || len(options) > MaxCandidates {
		return options
	}
	switch lang {
	case "cpp":
		if len(options) > 1 {
			return narrowCPPLiteral(options, args)
		}
	case "ql", "swift":
		var found []decl
		for _, dec := range options {
			if args.count != dec.params.count {
				continue
			}
			ok := true
			if lang == "swift" {
				for pos, name := range dec.params.labels {
					if pos >= len(args.labels) || args.labels[pos] != name {
						ok = false
						break
					}
				}
			}
			if ok {
				found = append(found, dec)
			}
		}
		return found
	}
	return options
}

// Accept only exact, unqualified scalar signature matches. Deduced, default,
// converted, template and variadic forms cannot prove a unique overload.
func narrowCPPLiteral(options []decl, args argShape) []decl {
	if !args.exact || len(args.literal) == 0 {
		return options
	}
	var found []decl
	for _, dec := range options {
		if !dec.params.exact || len(dec.params.literal) != len(args.literal) {
			return options
		}
		exact := true
		for pos, want := range dec.params.literal {
			exact = exact && args.literal[pos] == want
		}
		if exact {
			found = append(found, dec)
		}
	}
	if len(found) == 0 {
		return options
	}
	return found
}

// caller is what the file of a deferred reference says beside the reference.
type caller struct {
	path, module string
	goImports    []string
}

// bindDeferred resolves a deferred reference against any origins store using
// the same lookup, re-export, Python-child, and narrowing rules as documents.
func bindDeferred(o origins, noteLeftOut func(lang, set string), from caller, ref deferredRef) ([]decl, relation.UnresolvedCallReason) {
	if ref.kind == deferNamed {
		return bindByName(o, ref)
	}
	found, basis := bindOrigin(o, noteLeftOut, from, ref)
	if len(found) > 0 || basis != relation.ReasonImportBinding {
		return found, basis
	}
	if callform.Apart(ref.lang, ref.runs) {
		return bindByName(o, ref)
	}
	if ref.written {
		basis = relation.ReasonUnresolvedTarget
	}
	return nil, basis
}

func bindOrigin(o origins, noteLeftOut func(lang, set string), from caller, ref deferredRef) ([]decl, relation.UnresolvedCallReason) {
	switch ref.kind {
	case deferNone:
		return nil, relation.ReasonUnresolvedTarget
	case deferGoPackage:
		fns, cert, set := o.goPackageFunctions(ref.dir, ref.pkg, ref.name)
		if cert == uncertainLeftOut {
			noteLeftOut("go", set)
			return nil, relation.ReasonOriginLeftOut
		}
		if cert == uncertainOutsideScope {
			return nil, relation.ReasonOutsideScope
		}
		if cert != certain {
			return nil, relation.ReasonIncompletePackage
		}
		if len(fns) == 0 {
			return nil, relation.ReasonUnresolvedTarget
		}
		return fns, relation.ReasonLexicalBinding

	case deferGoImport:
		return bindGoImport(o, noteLeftOut, from, ref)

	case deferPythonChild:
		var leftOut, outsideScope bool
		var leftOutSet string
		find := func(mod string) pythonModule {
			kind, cert, set := o.pythonModuleKind(mod)
			switch cert {
			case uncertainLeftOut:
				leftOut = true
				leftOutSet = set
			case uncertainOutsideScope:
				outsideScope = true
			default:
			}
			return kind
		}
		if !childEligible(from.module, ref.module, ref.relative, find) {
			if leftOut {
				noteLeftOut("python", leftOutSet)
				return nil, relation.ReasonOriginLeftOut
			}
			if outsideScope {
				return nil, relation.ReasonOutsideScope
			}
			return nil, relation.ReasonUnprovenSubmodule
		}
		mods, cert, set := o.moduleOrigins("python", ref.module, ref.name)
		if cert == uncertainLeftOut {
			noteLeftOut("python", set)
			return nil, relation.ReasonOriginLeftOut
		}
		if cert == uncertainOutsideScope {
			return nil, relation.ReasonOutsideScope
		}
		if cert != certain || len(mods) != 1 {
			return nil, relation.ReasonUnprovenSubmodule
		}
		opts := o.originDecls(mods[0], ref.name)
		if len(opts) != 1 || !opts[0].exported || !opts[0].direct {
			return nil, relation.ReasonUnprovenSubmodule
		}
		return opts, relation.ReasonImportBinding

	case deferModulePath, deferImport:
		if moduleIdentityOf(ref.lang).declared() {
			matched, cert, set := o.packageOrigins(ref.lang, ref.module, ref.name)
			found, basis := importedMember(o, noteLeftOut, ref.lang, ref.runs, matched, cert, set, ref.name)
			return narrowDecls(ref.lang, found, ref.args), basis
		}
		search := exportSearch{origins: o, noteLeftOut: noteLeftOut, lang: ref.lang, caller: from.path, passed: map[string]bool{}}
		found, basis := search.find(from.path, ref.module, ref.name, 0)
		return narrowDecls(ref.lang, runnable(ref.lang, ref.runs, found), ref.args), basis
	}
	return nil, relation.ReasonUnresolvedTarget
}

// importedMember selects the exported declarations an import's origins give
// name. Full analysis and file summaries both decide through it.
func importedMember(o origins, noteLeftOut func(lang, set string), lang, runs string, matched []decl, cert certainty, leftOutSet, name string) ([]decl, relation.UnresolvedCallReason) {
	switch cert {
	case uncertainLeftOut:
		noteLeftOut(lang, leftOutSet)
		return nil, relation.ReasonOriginLeftOut
	case uncertainOutsideScope:
		return nil, relation.ReasonOutsideScope
	case uncertainAmbiguous:
		return nil, relation.ReasonAmbiguousImport
	default:
	}
	// A package spread over more files than can be compared proves nothing.
	if len(matched) > MaxCandidates {
		return nil, relation.ReasonImportBinding
	}
	var found []decl
	for _, origin := range matched {
		for _, dec := range o.originDecls(origin, name) {
			if !dec.exported || origin.index != 0 && !dec.static {
				continue
			}
			found = append(found, dec)
			if len(found) > MaxCandidates {
				return found, relation.ReasonCandidateOverflow
			}
		}
	}
	return runnable(lang, runs, found), relation.ReasonImportBinding
}

// runnable keeps what a call of its kind can run. Rust keeps modules and
// functions of one name apart, and only the function can be called.
func runnable(lang, runs string, found []decl) []decl {
	function := func(dec decl) bool { return dec.kind == callform.Function }
	only := lang == "rust" && runs == callform.Function && slices.ContainsFunc(found, function)
	return slices.DeleteFunc(found, func(dec decl) bool { return !answers(lang, runs, dec.kind) || only && !function(dec) })
}

var _ origins = (*summaryView)(nil)

func (v *summaryView) declFrom(f File, d summaryDecl) decl {
	id := ""
	if v.root != "" {
		id = nodeID(filePrefix(v.root, f), d.index, d.node)
	}
	return decl{
		id:        id,
		file:      f.Path,
		index:     d.index,
		node:      d.node,
		kind:      d.kind,
		name:      d.name,
		qualified: d.qualified,
		exported:  d.exported,
		static:    d.static,
		direct:    d.direct,
		params:    d.params,
	}
}

func (v *summaryView) moduleOrigins(lang, module, name string) ([]decl, certainty, string) {
	if module == "" {
		return nil, certain, ""
	}
	if set, leftOut := v.leftOut.moduleLeftOut(lang, module, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	docs := v.modules[moduleKey(lang, module)]
	var matched []decl
	for _, ef := range docs {
		if !ef.hasRoot {
			continue
		}
		if ef.rebinds {
			return nil, uncertainLeftOut, module
		}
		matched = append(matched, v.declFrom(ef.file, ef.rootDecl))
		if len(matched) > MaxCandidates {
			break
		}
	}
	if len(matched) > 1 {
		return nil, uncertainAmbiguous, ""
	}
	return matched, certain, ""
}

func (v *summaryView) packageOrigins(lang, pkg, name string) ([]decl, certainty, string) {
	if pkg == "" {
		return nil, certain, ""
	}
	if set, leftOut := v.leftOut.packageLeftOut(lang, pkg, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	entries := v.pkgEntries[namespace{lang, pkg}]
	if len(entries) == 0 {
		return nil, certain, ""
	}
	out := make([]decl, 0, len(entries))
	for _, e := range entries {
		out = append(out, v.declFrom(e.file, e.decl))
	}
	return out, certain, ""
}

func (v *summaryView) locate(lang, from, written string) importTarget {
	return v.leftOut.certainPlace(lang, v.layout.locate(lang, from, written))
}

func (v *summaryView) goPackage(dir string) ([]goFile, certainty, string) {
	if set, leftOut := v.leftOut.goDirLeftOut(dir, goClause); leftOut {
		return nil, uncertainLeftOut, set
	}
	return v.goFiles[dir], certain, ""
}

func (v *summaryView) goPackageFunctions(dir, pkg, name string) ([]decl, certainty, string) {
	if set, leftOut := v.leftOut.goDirLeftOut(dir, name); leftOut {
		return nil, uncertainLeftOut, set
	}
	entries := v.goFuncs[goFunction{dir, pkg, name}]
	if len(entries) == 0 {
		return nil, certain, ""
	}
	out := make([]decl, 0, len(entries))
	for _, e := range entries {
		out = append(out, v.declFrom(e.file, e.decl))
	}
	return out, certain, ""
}

func (v *summaryView) originDecls(origin decl, name string) []decl {
	ef := v.byPath[origin.file]
	if ef == nil {
		return nil
	}
	var out []decl
	for _, d := range ef.decls {
		if d.index != 0 && d.scope == origin.index && d.name == name {
			out = append(out, v.declFrom(ef.file, d))
		}
	}
	return out
}

func (v *summaryView) originReexport(origin decl, name string) (reexport, bool) {
	ef := v.byPath[origin.file]
	if ef == nil {
		return reexport{}, false
	}
	for _, r := range ef.reexports {
		if r.scope == origin.index && r.alias == name {
			return reexport{invalid: r.invalid, module: r.module, name: r.name}, true
		}
	}
	return reexport{}, false
}

func (v *summaryView) originStars(origin decl) []string {
	if ef := v.byPath[origin.file]; ef != nil {
		return ef.stars
	}
	return nil
}

func (v *summaryView) pythonModuleKind(module string) (pythonModule, certainty, string) {
	if set, leftOut := v.leftOut.pythonLeftOut(lastSegment(module)); leftOut {
		return pythonUnknown, uncertainLeftOut, set
	}
	candidates := v.modules[moduleKey("python", module)]
	if len(candidates) != 1 || v.writes[module] {
		return pythonUnknown, certain, ""
	}
	return moduleKind(candidates[0].py, candidates[0].recovered)
}
