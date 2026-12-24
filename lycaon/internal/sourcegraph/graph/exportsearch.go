package graph

import (
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// exportSearch finds what modules export by following explicit re-exports. It
// never chooses through an unresolved module, an omitted file that could define
// the same module, or a competing declaration.
type exportSearch struct {
	origins     origins
	noteLeftOut func(lang, set string)
	lang        string
	// caller is the file whose call is being bound, when it is one.
	caller string
	// passed holds the files whose export * were already followed.
	passed map[string]bool
}

// find looks for the export name of the module that a specifier in the file
// from refers to.
func (w *exportSearch) find(from, specifier, name string, hops int) ([]decl, relation.UnresolvedCallReason) {
	if hops >= MaxCandidates {
		return nil, relation.ReasonReexportLimit
	}
	to := w.origins.locate(w.lang, from, specifier)
	switch to.place {
	case placeHere:
	case placeUnread:
		w.noteLeftOut(w.lang, to.name)
		return nil, relation.ReasonOriginLeftOut
	case placeOutsideScope:
		return nil, relation.ReasonOutsideScope
	default:
		return nil, w.missing()
	}
	matched, cert, leftOutSet := w.origins.moduleOrigins(w.lang, to.name, name)
	switch {
	case cert == uncertainLeftOut:
		w.noteLeftOut(w.lang, leftOutSet)
		return nil, relation.ReasonOriginLeftOut
	case cert == uncertainOutsideScope:
		return nil, relation.ReasonOutsideScope
	case cert != certain || len(matched) > 1:
		return nil, w.ambiguous()
	case len(matched) == 0:
		return nil, w.missing()
	}
	return w.exported(matched[0], name, hops)
}

// exported looks for an export name in the module origin.
func (w *exportSearch) exported(origin decl, name string, hops int) ([]decl, relation.UnresolvedCallReason) {
	direct := w.origins.originDecls(origin, name)
	to, ok := w.origins.originReexport(origin, name)
	switch {
	case !ok:
		visible := slices.DeleteFunc(direct, func(dec decl) bool { return !dec.exported && !w.sees(dec) })
		if len(visible) == 0 && name != "" && name != webDefault {
			return w.behindStars(origin, name, hops+1)
		}
		return visible[:min(len(visible), MaxCandidates+1)], relation.ReasonImportBinding
	case to.invalid:
		return nil, relation.ReasonAmbiguousModule
	case to.module == "":
		return w.origins.originDecls(origin, to.name), relation.ReasonImportBinding
	case slices.ContainsFunc(direct, func(dec decl) bool { return dec.exported }):
		return nil, relation.ReasonConflictingExport
	}
	return w.find(origin.file, to.module, to.name, hops+1)
}

// sees reports a private function of a Rust module that the caller is part of.
func (w *exportSearch) sees(dec decl) bool {
	if w.lang != "rust" || w.caller == "" || dec.kind != "function" {
		return false
	}
	around := strings.TrimSuffix(dec.file, ".rs")
	if has("lib main mod", path.Base(around)) {
		around = path.Dir(around)
	}
	return dec.file == w.caller || around == "." || strings.HasPrefix(w.caller, around+"/")
}

// behindStars looks through every export * of a module. In a program that runs,
// at most one of them supplies the name.
func (w *exportSearch) behindStars(origin decl, name string, hops int) ([]decl, relation.UnresolvedCallReason) {
	if origin.index != 0 || w.passed[origin.file] {
		return nil, relation.ReasonImportBinding
	}
	w.passed[origin.file] = true
	var found []decl
	basis := relation.ReasonImportBinding
	for _, module := range w.origins.originStars(origin) {
		decls, reason := w.find(origin.file, module, name, hops)
		for _, dec := range decls {
			if !slices.ContainsFunc(found, func(have decl) bool { return have.file == dec.file && have.index == dec.index }) {
				found = append(found, dec)
			}
		}
		if len(decls) == 0 && reason != relation.ReasonImportBinding {
			basis = reason
		}
	}
	if len(found) > 0 {
		basis = relation.ReasonImportBinding
	}
	return found, basis
}

// missing is the reason for an import whose module is not here. Scripts have
// one reason for a specifier that names no file or more than one.
func (w *exportSearch) missing() relation.UnresolvedCallReason {
	if has(webLanguages, w.lang) {
		return relation.ReasonAmbiguousModule
	}
	return relation.ReasonImportBinding
}

func (w *exportSearch) ambiguous() relation.UnresolvedCallReason {
	if has(webLanguages, w.lang) {
		return relation.ReasonAmbiguousModule
	}
	return relation.ReasonAmbiguousImport
}
