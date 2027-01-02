package graph

import (
	"path"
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

func (u *unit) argShape(i int, args []int) argShape {
	shape := argShape{count: len(args)}
	switch u.file.Lang {
	case "elixir":
		shape.count = elixirArity(u, i, args)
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
			for pos, a := range args {
				if u.nodes[a].Kind != "number_literal" {
					ok = false
					break
				}
				literal := u.raw(a)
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

// narrowedByArguments lists the languages in which the arguments of a call
// choose between declarations of one name.
const narrowedByArguments = "cpp elixir ql swift"

func narrowDecls(lang string, options []decl, args argShape) []decl {
	if len(options) == 0 || len(options) > MaxCandidates {
		return options
	}
	switch lang {
	case "cpp":
		if len(options) > 1 {
			return narrowCPPLiteral(options, args)
		}
	case "elixir":
		// Of a module that two files define, one replaces the other.
		if slices.ContainsFunc(options, func(dec decl) bool { return dec.file != options[0].file }) {
			return options
		}
		// The number of arguments is part of the name.
		var found []decl
		for _, dec := range options {
			if p := dec.params; !p.exact || p.count-int(p.optional) <= args.count && args.count <= p.count {
				found = append(found, dec)
			}
		}
		return found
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
	goImports    []implicitGoImport
}

// bindDeferred resolves a deferred reference against any origins store using
// the same lookup, re-export, Python-child, and narrowing rules as documents.
func bindDeferred(o origins, noteLeftOut func(lang, set string), from caller, ref deferredRef) ([]decl, relation.UnresolvedCallReason) {
	if ref.kind == deferNamed {
		if ref.relative {
			ref.module = from.module
		}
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
	case deferNamed:
		return bindByName(o, ref)
	case deferGoPackage:
		tested := isGoTest(from.path) && path.Dir(from.path) == ref.dir
		fns, cert, set := o.goPackageFunctions(ref.dir, ref.pkg, ref.name, tested)
		if cert == uncertainLeftOut {
			noteLeftOut("go", set)
			return nil, relation.ReasonOriginLeftOut
		}
		if cert != certain {
			return nil, relation.ReasonIncompletePackage
		}
		fns = goVisible(fns, from.path, ref.dir, false)
		if len(fns) == 0 {
			return nil, relation.ReasonUnresolvedTarget
		}
		return fns, relation.ReasonLexicalBinding

	case deferGoImport:
		return bindGoImport(o, noteLeftOut, from, ref)

	case deferPythonChild:
		var leftOut bool
		var leftOutSet string
		target := o.locate("python", from.path, ref.module)
		if target.place != placeHere {
			return nil, relation.ReasonUnprovenSubmodule
		}
		logical := ref.module
		var root string
		if ref.relative {
			logical = target.module
			root = strings.TrimSuffix(target.name, strings.ReplaceAll(logical, ".", "/"))
		}
		find := func(mod string) pythonModule {
			if ref.relative {
				mod = root + strings.ReplaceAll(mod, ".", "/")
			}
			kind, cert, set := o.pythonModuleKind(mod)
			if cert == uncertainLeftOut {
				leftOut, leftOutSet = true, set
			}
			return kind
		}
		if ref.module == "" {
			return nil, relation.ReasonDynamicReceiver
		}
		if !childEligible(from.module, logical, ref.relative, find) {
			if leftOut {
				noteLeftOut("python", leftOutSet)
				return nil, relation.ReasonOriginLeftOut
			}
			return nil, relation.ReasonUnprovenSubmodule
		}
		mods, cert, set := o.moduleOrigins("python", target.name, ref.name)
		if cert == uncertainLeftOut {
			noteLeftOut("python", set)
			return nil, relation.ReasonOriginLeftOut
		}
		if cert != certain || len(mods) != 1 {
			return nil, relation.ReasonUnprovenSubmodule
		}
		opts := o.originDecls(mods[0], ref.name)
		if len(opts) != 1 || opts[0].reach != publicReach || !opts[0].direct {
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
// name. Syntax and stored facts both decide through it.
func importedMember(o origins, noteLeftOut func(lang, set string), lang, runs string, matched []decl, cert certainty, leftOutSet, name string) ([]decl, relation.UnresolvedCallReason) {
	switch cert {
	case uncertainLeftOut:
		noteLeftOut(lang, leftOutSet)
		return nil, relation.ReasonOriginLeftOut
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
			if dec.reach != publicReach || origin.index != 0 && !dec.static {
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
