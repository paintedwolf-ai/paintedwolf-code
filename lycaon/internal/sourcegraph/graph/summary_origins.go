package graph

import (
	"context"
	"strconv"
	"strings"
)

type deferredKind uint8

const (
	deferNone deferredKind = iota
	deferImport
	deferGoPackage
	deferPythonChild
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
	lang     string
	module   string
	name     string
	dir      string
	pkg      string
	relative bool
	args     argShape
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

// bindDeferred resolves a deferred reference against any origins store using
// the same lookup, re-export, Python-child, and narrowing rules as documents.
func bindDeferred(o origins, noteLeftOut func(lang, set string), callerModule string, ref deferredRef) ([]decl, string) {
	switch ref.kind {
	case deferNone:
		return nil, "unresolved_target"
	case deferGoPackage:
		fns, cert, set := o.goPackageFunctions(ref.dir, ref.pkg, ref.name)
		if cert == uncertainLeftOut {
			noteLeftOut("go", set)
			return nil, "origin_left_out"
		}
		if cert != certain {
			return nil, "incomplete_package"
		}
		return fns, "lexical_binding"

	case deferPythonChild:
		var leftOut bool
		var leftOutSet string
		find := func(mod string) pythonModule {
			kind, cert, set := o.pythonModuleKind(mod)
			if cert == uncertainLeftOut {
				leftOut = true
				leftOutSet = set
			}
			return kind
		}
		if !childEligible(callerModule, ref.module, ref.relative, find) {
			if leftOut {
				noteLeftOut("python", leftOutSet)
				return nil, "origin_left_out"
			}
			return nil, "unproven_submodule"
		}
		mods, cert, set := o.moduleOrigins("python", ref.module)
		if cert == uncertainLeftOut {
			noteLeftOut("python", set)
			return nil, "origin_left_out"
		}
		if cert != certain || len(mods) != 1 {
			return nil, "unproven_submodule"
		}
		opts := o.originDecls(mods[0], ref.name)
		if len(opts) != 1 || !opts[0].exported || !opts[0].direct {
			return nil, "unproven_submodule"
		}
		return opts, "import_binding"

	case deferImport:
		var matched []decl
		var cert certainty
		var set string
		if has("java c_sharp kotlin scala php elixir clojure", ref.lang) {
			matched, cert, set = o.packageOrigins(ref.lang, ref.module)
		} else {
			matched, cert, set = o.moduleOrigins(ref.lang, ref.module)
		}
		if cert == uncertainLeftOut {
			noteLeftOut(ref.lang, set)
			return nil, "origin_left_out"
		}
		if cert == uncertainAmbiguous {
			if has("javascript typescript", ref.lang) {
				return nil, "ambiguous_module"
			}
			return nil, "ambiguous_import"
		}
		if has("javascript typescript", ref.lang) {
			return resolveWebOrigin(o, noteLeftOut, ref.lang, matched, cert, set, ref.name)
		}
		var found []decl
		for _, origin := range matched {
			for _, dec := range o.originDecls(origin, ref.name) {
				if !dec.exported || origin.index != 0 && !dec.static {
					continue
				}
				found = append(found, dec)
				if len(found) > MaxCandidates {
					return found, "candidate_overflow"
				}
			}
		}
		return narrowDecls(ref.lang, found, ref.args), "import_binding"
	}
	return nil, "unresolved_target"
}

var _ origins = (*summaryView)(nil)

func (v *summaryView) prepareLeftOut(ctx context.Context, s *Source) error {
	var visible func(File) bool
	if s != nil {
		if pv, ok := s.view.(PathVisibility); ok {
			visible = pv.PathVisible
		}
	}
	v.leftOut.init(s != nil && s.partial, visible)
	for _, o := range v.omissions {
		if err := v.leftOut.add(ctx, s, v.packages, o); err != nil {
			return err
		}
	}
	for _, m := range v.docs {
		if m.exports.recovered {
			if err := v.leftOut.add(ctx, s, v.packages, omission{m.exports.file, "parse_recovery"}); err != nil {
				return err
			}
		}
	}
	return nil
}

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

func (v *summaryView) moduleOrigins(lang, module string) ([]decl, certainty, string) {
	if module == "" {
		return nil, certain, ""
	}
	if set, _, leftOut := v.leftOut.moduleLeftOut(lang, module); leftOut {
		return nil, uncertainLeftOut, set
	}
	docs := v.modules[moduleKey(lang, module)]
	var matched []decl
	for _, m := range docs {
		if m.exports.recovered || len(m.exports.decls) == 0 {
			continue
		}
		matched = append(matched, v.declFrom(m.exports.file, m.exports.decls[0]))
		if len(matched) > MaxCandidates {
			break
		}
	}
	if len(matched) > 1 {
		return nil, uncertainAmbiguous, ""
	}
	return matched, certain, ""
}

func (v *summaryView) packageOrigins(lang, pkg string) ([]decl, certainty, string) {
	if pkg == "" {
		return nil, certain, ""
	}
	if set, _, leftOut := v.leftOut.packageLeftOut(lang, pkg); leftOut {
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

func (v *summaryView) goPackageFunctions(dir, pkg, name string) ([]decl, certainty, string) {
	if set, _, leftOut := v.leftOut.goDirLeftOut(dir); leftOut {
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
	m := v.byPath[origin.file]
	if m == nil {
		return nil
	}
	var out []decl
	for _, d := range m.exports.decls {
		if d.index != 0 && d.scope == origin.index && d.name == name {
			out = append(out, v.declFrom(m.exports.file, d))
		}
	}
	return out
}

func (v *summaryView) originReexport(origin decl, name string) (reexport, bool) {
	m := v.byPath[origin.file]
	if m == nil {
		return reexport{}, false
	}
	for _, r := range m.exports.reexports {
		if r.scope == origin.index && r.alias == name {
			return reexport{invalid: r.invalid, module: r.module, name: r.name}, true
		}
	}
	return reexport{}, false
}

func (v *summaryView) pythonModuleKind(module string) (pythonModule, certainty, string) {
	if set, _, leftOut := v.leftOut.pythonLeftOut(); leftOut {
		return pythonUnknown, uncertainLeftOut, set
	}
	candidates := v.modules[moduleKey("python", module)]
	if len(candidates) != 1 || v.writes[module] {
		return pythonUnknown, certain, ""
	}
	return candidates[0].exports.py, certain, ""
}
