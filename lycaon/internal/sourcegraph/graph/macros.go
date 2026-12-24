package graph

import (
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Keys of the package index for what is found by more than a package name. A
// blank cannot occur in a package name.
const (
	moduleKeyword   = "mod "
	macroUseKeyword = "macro_use "
)

// runs is the kind of declaration a call runs.
func (d *document) runs(i int) string {
	return callform.Runs(d.unit.file.Lang, d.unit.nodes[i].Kind)
}

// answers reports whether a call that runs one kind can run a declaration of
// another. A macro or event with a call form of its own shares no names with
// functions.
func answers(lang, runs, kind string) bool {
	if runs == callform.Macro || runs == callform.Event {
		return kind == runs
	}
	return !callform.Apart(lang, kind)
}

// visible keeps the declarations of one scope that site i can run. A Rust
// macro is in scope from its definition on, and a later one replaces it.
func (d *document) visible(i int, runs string, list []binding) []binding {
	lang := d.unit.file.Lang
	fits := func(b binding) bool { return answers(lang, runs, b.kind) }
	if !slices.ContainsFunc(list, func(b binding) bool { return !fits(b) }) && runs != callform.Macro {
		return list
	}
	var out []binding
	for _, b := range list {
		if !fits(b) || lang == "rust" && runs == callform.Macro && b.index >= i {
			continue
		}
		if lang == "rust" && runs == callform.Macro {
			out = out[:0]
		}
		out = append(out, b)
	}
	return out
}

// proven reports the one declaration that a call certainly runs.
func proven(options []decl, basis relation.UnresolvedCallReason) bool {
	return len(options) == 1 && !namedOnly(basis) &&
		(options[0].kind == callform.Function || options[0].kind == callform.Macro || options[0].kind == callform.Event)
}

// namedOnly reports candidates found by nothing but their name.
func namedOnly(basis relation.UnresolvedCallReason) bool {
	return basis == relation.ReasonUndeclaredMacro || basis == relation.ReasonUndeclaredEvent
}

func undeclared(runs string) relation.UnresolvedCallReason {
	switch runs {
	case callform.Macro:
		return relation.ReasonUndeclaredMacro
	case callform.Event:
		return relation.ReasonUndeclaredEvent
	}
	return relation.ReasonUnresolvedTarget
}

// bindByName finds a macro or event that the caller's file does not declare. A
// Rust macro in textual scope is proven; any other of that name is a candidate.
func bindByName(o origins, ref deferredRef) ([]decl, relation.UnresolvedCallReason) {
	if ref.lang == "rust" && ref.kind == deferNamed {
		if found := rustMacroInScope(o, ref.module.name, ref.name); found != nil {
			return []decl{*found}, relation.ReasonLexicalBinding
		}
	}
	found, cert, _ := o.packageOrigins(ref.lang, ref.runs+" "+ref.name, ref.name)
	switch cert {
	case uncertainLeftOut:
		return nil, relation.ReasonOriginLeftOut
	case uncertainOutsideScope:
		return nil, relation.ReasonOutsideScope
	default:
		return found, undeclared(ref.runs)
	}
}

// rustMacroInScope follows the mod items that lead to a module. Each carries
// the macros defined before it in its file into the module.
func rustMacroInScope(o origins, module, name string) *decl {
	for range MaxCandidates {
		item := rustModItem(o, module)
		if item == nil {
			return nil
		}
		if found := rustMacroBefore(o, item.file, name, item.index, MaxCandidates); found != nil {
			return found
		}
		module = moduleName(File{Path: item.file, Lang: "rust"})
	}
	return nil
}

// rustModItem is the one mod item that loads a module's file.
func rustModItem(o origins, module string) *decl {
	items, cert, _ := o.packageOrigins("rust", moduleKeyword+module, lastSegment(module))
	if cert != certain {
		return nil
	}
	var found []decl
	for _, item := range items {
		// A mod item names a file beside its own only in a crate root, and
		// no mod item loads a crate root.
		own := moduleName(File{Path: item.file, Lang: "rust"})
		if !strings.HasPrefix(module, own+".") {
			if loads, _, _ := o.packageOrigins("rust", moduleKeyword+own, lastSegment(own)); len(loads) > 0 && !isCrateEntry(File{Path: item.file, Lang: "rust"}) {
				continue
			}
		}
		found = append(found, item)
	}
	if len(found) != 1 {
		return nil
	}
	return &found[0]
}

// rustMacroBefore is the last macro of a name that a file defines, or takes
// from a #[macro_use] module, before a node.
func rustMacroBefore(o origins, file, name string, before, depth int) *decl {
	if depth == 0 {
		return nil
	}
	var last *decl
	at := -1
	for _, dec := range o.originDecls(decl{file: file}, name) {
		if dec.kind == callform.Macro && dec.index < before && dec.index > at {
			last, at = &dec, dec.index
		}
	}
	uses, _, _ := o.packageOrigins("rust", macroUseKeyword+file, name)
	for _, use := range uses {
		if use.index >= before || use.index < at {
			continue
		}
		if found := rustMacroOf(o, use, name, depth-1); found != nil {
			last, at = found, use.index
		}
	}
	return last
}

// rustMacroOf is the macro a module exposes under #[macro_use].
func rustMacroOf(o origins, use decl, name string, depth int) *decl {
	inline := o.originDecls(use, name)
	for k := len(inline) - 1; k >= 0; k-- {
		if inline[k].kind == callform.Macro {
			return &inline[k]
		}
	}
	for _, module := range rustModuleFiles(use.file, use.name) {
		files, cert, _ := o.moduleOrigins("rust", module, name)
		if item := rustModItem(o, module); cert != certain || len(files) != 1 || item == nil || item.file != use.file || item.index != use.index {
			continue
		}
		return rustMacroBefore(o, files[0].file, name, MaxFileBytes, depth)
	}
	return nil
}

// rustModuleFiles names the modules that a mod item in file can load: one
// beneath the file, or one beside it when the file is a crate root.
func rustModuleFiles(file, name string) []string {
	beneath := moduleName(File{Path: file, Lang: "rust"}) + "." + name
	beside := strings.ReplaceAll(path.Join(path.Dir(file), name), "/", ".")
	if beneath == beside {
		return []string{beneath}
	}
	return []string{beneath, beside}
}

// namedExports are the macros, events and modules of a file that others find
// by name.
func (d *document) namedExports(add func(name string, index int)) {
	lang := d.unit.file.Lang
	for i := 1; i < len(d.unit.nodes); i++ {
		b, ok := d.definitions[i]
		if !ok {
			continue
		}
		if callform.Apart(lang, b.kind) {
			add(b.kind+" "+b.name, i)
		}
		if lang != "rust" || d.owner[i] != 0 || d.unit.nodes[i].Kind != "mod_item" {
			continue
		}
		if d.unit.field(i, "body") < 0 {
			for _, module := range rustModuleFiles(d.unit.file.Path, b.name) {
				add(moduleKeyword+module, i)
			}
		}
		if d.unit.attribute(i, "macro_use") {
			add(macroUseKeyword+d.unit.file.Path, i)
		}
	}
}

// attribute reports a Rust attribute written before an item.
func (u *unit) attribute(i int, name string) bool {
	for p := u.previous(i); p > 0 && u.nodes[p].Kind == "attribute_item"; p = u.previous(p) {
		if strings.Trim(u.raw(p), "#[] \t\n") == name {
			return true
		}
	}
	return false
}

// rustMacroExported reports a macro that a use declaration beside it gives a
// path.
func (u *unit) rustMacroExported(i int, name string) bool {
	for j := u.next[i]; j != 0; j = u.next[j] {
		if u.nodes[j].Kind == "use_declaration" && strings.HasPrefix(u.raw(j), "pub") && u.name(u.field(j, "argument")) == name {
			return true
		}
	}
	return false
}

// macroCallee is the name of a Julia macro call, and the module written before
// it or -1.
func (u *unit) macroCallee(i int) (name, module int) {
	module = -1
	for j := u.first[i]; j != 0; j = u.next[j] {
		switch u.nodes[j].Kind {
		case "macro_identifier":
			return j, module
		case "field_expression":
			return u.macroCallee(j)
		}
		module = j
	}
	return -1, -1
}
