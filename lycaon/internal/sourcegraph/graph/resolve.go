package graph

import (
	"context"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func (a *analysis) resolve(ctx context.Context, s *Source) error {
	if !a.request.bindings() {
		return nil
	}
	a.namespaces()
	if err := a.prepareOrigins(ctx, s); err != nil {
		return err
	}
	var structures *structuralIndex
	if a.request["refs"] || a.request["edges"] || a.request["imports"] {
		structures = indexStructures(a.docs)
	}
	for _, d := range a.docs {
		if d.unit.malformed {
			continue
		}
		for i := range d.unit.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.unit.file.Lang == "circom" && d.unit.nodes[i].Kind == "signal_declaration_statement" {
				d.signal(i)
			}
			d.formImport(i)
			d.loadImport(i)
			d.slots(i)
		}
		a.writes.include(d.modifiedModules())
		if d.unit.file.Lang == "python" {
			d.finalizePythonExports()
		}
	}
	for _, d := range a.docs {
		if d.unit.malformed {
			continue
		}
		pass := flowPass{doc: d}
		if a.request["edges"] && d.unit.file.Lang == "python" {
			pass.versionLimits()
		}
		if a.request["refs"] || a.request["edges"] || d.unit.file.Lang == "proto" && a.request["imports"] {
			structures.resolve(d)
		}
		for i, n := range d.unit.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.unit.file.Lang == "circom" && n.Kind == "member_expression" && (a.request["refs"] || a.request["edges"]) {
				d.wire(i)
			}
			if a.request.calls() && d.callSite(i) {
				d.invoke(i)
			}
			if a.request["edges"] {
				pass.flow(i)
			}
		}
	}
	return nil
}

func (d *document) callSite(i int) bool {
	if !d.provider.call(d.unit.nodes[i].Kind) {
		return false
	}
	if _, def := d.definitions[i]; def {
		return false
	}
	return d.unit.formSite(i)
}
func (u *unit) target(i int) string {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" {
		return u.dartTarget(i)
	}

	j := u.callee(i)
	target := u.name(j)
	if obj := u.field(i, "object", "receiver"); obj >= 0 && obj != j {
		target = u.name(obj) + "." + target
	}
	return strings.ReplaceAll(target, "::", ".")
}

// callee is the node naming what a call invokes, or -1. A Dart argument
// selector follows its callee instead of containing it.
func (u *unit) callee(i int) int {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" {
		return -1
	}
	j := u.field(i, "function", "name", "command", "callee", "method", "target", "command_name")
	if j < 0 && u.first[i] > 0 {
		j = u.first[i]
	}
	return j
}

func (d *document) lookup(i int, target string, deferred *deferredRef) ([]decl, string) {
	if d.unit.file.Lang == "vue" {
		for p := d.unit.nodes[i].Parent; p > 0; p = d.unit.nodes[p].Parent {
			if d.unit.nodes[p].Field == "scoped_event" {
				return nil, "template_scope"
			}
		}
	}
	if target == "" || d.unit.invokesReceiver(i) || d.unit.computed(d.unit.callee(i)) {
		return nil, "dynamic_dispatch"
	}
	target, valid := d.formLookup(i, target)
	if !valid {
		return nil, "dynamic_receiver"
	}
	if d.unit.file.Lang == "commonlisp" && d.unit.lispLocalFunction(i, target) {
		return nil, "shadowed_binding"
	}
	head, suffix, qualified := strings.Cut(target, ".")
	if d.unit.file.Lang == "move" && qualified {
		module, method, ok := strings.Cut(suffix, ".")
		if ok {
			head += "::" + module
			suffix = method
		}
	}
	for owner := d.owner[i]; ; owner = d.owner[owner] {
		if d.unit.file.Lang == "python" {
			// An enclosing class is not a closure for a method's free names.
			if owner != d.owner[i] && d.definitions[owner].kind == "class" {
				continue
			}
			if _, wildcard := d.imports[symbol{owner, "*"}]; wildcard {
				return nil, "wildcard_import"
			}
		}
		k := symbol{owner, head}
		if d.pyWrites[k] || d.shadowed(k, i) {
			return nil, "shadowed_binding"
		}
		local := d.symbols[k]
		if owner == 0 && d.unit.file.Lang == "go" && !qualified && d.packageName != "" {
			if deferred != nil {
				if imp, ok := d.imports[k]; ok {
					if len(local) > 0 {
						return nil, "conflicting_binding"
					}
					return d.analysis.lookupImport(d, imp, i, "", false, deferred)
				}
				*deferred = deferredRef{
					kind: deferGoPackage,
					lang: "go",
					dir:  path.Dir(d.unit.file.Path),
					pkg:  d.packageName,
					name: head,
				}
				return nil, "lexical_binding"
			}
			fns, cert, leftOutSet := d.analysis.origins.goPackageFunctions(path.Dir(d.unit.file.Path), d.packageName, head)
			if cert == uncertainLeftOut {
				d.analysis.noteLeftOut("go", leftOutSet)
				return nil, "origin_left_out"
			}
			if cert == uncertainOutsideScope {
				return nil, "outside_scope"
			}
			if cert != certain {
				return nil, "incomplete_package"
			}
			if imp, ok := d.imports[k]; ok {
				if len(fns) > 0 {
					return nil, "conflicting_binding"
				}
				return d.analysis.lookupImport(d, imp, i, "", false, deferred)
			}
			if len(fns) > 0 {
				return fns, "lexical_binding"
			}
			break
		}
		imp, ok := d.imports[k]
		if ok && len(local) > 0 {
			return nil, "conflicting_binding"
		}
		if ok {
			return d.analysis.lookupImport(d, imp, i, suffix, qualified, deferred)
		}
		if len(local) > 0 {
			if qualified {
				if len(local) != 1 || local[0].kind != "class" {
					return nil, "dynamic_receiver"
				}
				matches := d.symbols[symbol{local[0].index, suffix}]
				if len(matches) == 1 && !d.decls[matches[0].index].static {
					return nil, "dynamic_receiver"
				}
				return declsFor(d, matches), "static_member"
			}
			return declsFor(d, local), "lexical_binding"
		}
		if owner == 0 {
			break
		}
	}
	return nil, "unresolved_target"
}

func declsFor(d *document, list []binding) []decl {
	out := make([]decl, 0, len(list))
	for _, b := range list {
		out = append(out, d.decls[b.index])
	}
	return out
}

func (a *analysis) lookupImport(d *document, imp imported, i int, suffix string, qualified bool, deferred *deferredRef) ([]decl, string) {
	if imp.invalid {
		return importedMember(a.origins, a.noteLeftOut, d.unit.file.Lang, nil, certain, "", imp.name)
	}
	name := imp.name
	if qualified {
		if name != "" && !d.usesModulePaths() {
			return d.lookupChild(imp, i, suffix, deferred)
		}
		name = suffix
	}
	if d.usesModulePaths() {
		return a.lookupPath(d, imp, name, qualified, deferred)
	}
	if deferred != nil {
		*deferred = deferredRef{kind: deferImport, lang: d.unit.file.Lang, module: imp.module, name: name}
		return nil, "import_binding"
	}
	return importedMember(a.origins, a.noteLeftOut, d.unit.file.Lang, imp.origins, imp.certainty, imp.leftOutSet, name)
}

// usesModulePaths reports a language whose import names one path that can be
// a module, a member of its parent module, or both.
func (d *document) usesModulePaths() bool { return has("rust cairo", d.unit.file.Lang) }

// lookupPath takes the meaning of an imported path from its use: alias::name
// needs the path to be a module, and alias() needs it to be a member.
func (a *analysis) lookupPath(d *document, imp imported, name string, qualified bool, deferred *deferredRef) ([]decl, string) {
	full := imp.module
	if imp.name != "" {
		full += "." + imp.name
	}
	ref := deferredRef{kind: deferModulePath, lang: d.unit.file.Lang, module: full, name: name}
	if !qualified {
		cut := strings.LastIndexByte(full, '.')
		if cut < 0 {
			return nil, "import_binding"
		}
		ref.kind, ref.module, ref.name = deferImport, full[:cut], full[cut+1:]
	}
	matched := d.localModule(ref.module)
	if matched == nil && deferred != nil {
		*deferred = ref
		return nil, "import_binding"
	}
	if matched == nil {
		return bindDeferred(a.origins, a.noteLeftOut, d.module, ref)
	}
	return importedMember(a.origins, a.noteLeftOut, ref.lang, matched, certain, "", ref.name)
}

func (d *document) invoke(i int) {
	n := d.unit.nodes[i]
	target := d.unit.target(i)
	owner := d.definitions[d.owner[i]]
	args := d.unit.args(i)
	recv, member := d.unit.receiver(i)
	if recv >= 0 && member >= 0 && has(memberSyntax[d.unit.file.Lang].invocations, n.Kind) {
		target = d.unit.name(recv) + "." + d.unit.name(member)
	}
	if recv >= 0 && d.dynamicReceiver(i, recv) {
		d.unresolved(i, target, nil, "dynamic_receiver")
		return
	}
	candidates, basis := d.lookup(i, target, nil)
	candidates = d.narrow(candidates, args)
	if len(candidates) != 1 || candidates[0].kind != "function" {
		d.unresolved(i, target, candidates, basis)
		return
	}
	dec := candidates[0]
	returned, use := d.result(i)
	if returned == nil {
		d.gap(i, "calls", "unknown_result_use")
	}
	if d.unit.file.Lang == "circom" && (d.analysis.request["refs"] || d.analysis.request["edges"]) {
		if b, ok := d.analysis.bindingOf(dec); ok {
			d.component(i, b)
		}
	}
	r := d.analysis
	d.observe(i, dec.id, false)
	r.emit("calls", owner.qualified, dec.qualified, d.unit.file.Path, int64(n.Line), returned, d.ids[i], owner.id(), dec.id, int64(n.Column), use, d.unit.file.Lang)
	r.emit("refs", d.ids[i], target, dec.id, owner.id(), d.unit.file.Path, int64(n.Line), int64(n.Column), "resolved")
	r.emit("edges", owner.id(), dec.id, relation.EdgeInvokes, "proven", d.ids[i])
	r.emit("edges", d.ids[i], dec.id, relation.EdgeResolves, "proven", d.ids[i])
	if d.analysis.request["edges"] || d.analysis.request["arguments"] {
		if b, ok := d.analysis.bindingOf(dec); ok {
			d.connect(i, b, args)
		}
	}
}

// classifyUnresolved maps an unresolved call site's candidate option count and
// basis to its canonical resolution reason. Both full-document resolution and
// file-summary projection share this single owner.
func classifyUnresolved(optionCount int, basis string) string {
	switch {
	case optionCount > MaxCandidates:
		return "candidate_overflow"
	case optionCount > 1:
		return "ambiguous_target"
	case optionCount == 1:
		return "unknown_callable"
	case basis != "":
		return basis
	default:
		return "unbounded_dispatch"
	}
}

func (d *document) unresolved(i int, name string, options []decl, basis string) {
	r := d.analysis
	n := d.unit.nodes[i]
	limit := min(len(options), MaxCandidates, d.candidateRemaining)
	d.candidateRemaining -= limit
	bounded := len(options) > 1 && limit == len(options) && basis == "lexical_binding" && d.unit.file.Lang == "ql" && len(r.omissions) == 0
	reason := classifyUnresolved(len(options), basis)
	if len(options) > limit && limit < MaxCandidates {
		reason = "candidate_budget"
		d.gap(i, "call_candidates", reason)
	} else if reason == "candidate_overflow" {
		d.gap(i, "call_candidates", reason)
	}
	r.emit("unresolved_calls", d.ids[i], d.ids[d.owner[i]], nullable(name), d.unit.file.Path, int64(n.Line), int64(n.Column), reason, bit(bounded))
	r.emit("refs", d.ids[i], name, nil, d.ids[d.owner[i]], d.unit.file.Path, int64(n.Line), int64(n.Column), reason)
	for _, dec := range options[:limit] {
		d.observe(i, dec.id, true)
		r.emit("call_candidates", d.ids[i], dec.id, basis)
	}
	for _, rel := range []string{"calls", "refs", "edges", "arguments"} {
		d.gap(i, rel, reason)
	}
}

func (d *document) result(i int) (any, string) {
	owner := d.owner[i]
	for child := i; ; {
		parent := d.unit.nodes[child].Parent
		if parent < 0 {
			return nil, "unknown"
		}
		n := d.unit.nodes[parent]
		switch n.Kind {
		case "let_binding":
			if d.unit.file.Lang == "ocaml" && d.unit.nodes[child].Field == "body" && (parent == owner || n.Parent == owner) {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "function_definition":
			if d.unit.file.Lang == "r" && d.unit.nodes[child].Field == "body" {
				return int64(1), "implicit"
			}
			if parent == owner && d.provider.tail {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "list", "list_lit":
			if d.unit.file.Lang == "clojure" && parent == owner && d.unit.next[child] == 0 {
				return int64(1), "implicit"
			}
			if d.unit.file.Lang == "scheme" && d.unit.raw(d.unit.first[parent]) == "letrec" && d.unit.next[child] == 0 {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "parenthesized_expression", "expression_list", "arguments_list", "expression":
			if d.unit.next[child] != 0 || d.unit.first[parent] != child {
				return int64(0), "wrapped"
			}
		case "return_statement", "return_expression", "return", "arrow_expression_clause":
			return int64(1), "return"
		case "await", "await_expression":
			return int64(0), "awaited"
		case "assignment", "assignment_expression", "short_var_declaration", "variable_declarator", "assignment_statement":
			if d.unit.file.Lang == "julia" && parent == owner && d.unit.next[child] == 0 {
				return int64(1), "implicit"
			}
			return int64(0), "assigned"
		case "argument_list", "arguments", "argument", "value_arguments", "value_argument":
			return int64(0), "argument"
		case "block", "body_statement", "expression_statement", "statements", "function_body", "do_block":
			if n.Kind == "function_body" && has("kotlin dart", d.unit.file.Lang) && strings.HasPrefix(strings.TrimSpace(d.unit.raw(parent)), "=") {
				return int64(1), "implicit"
			}
			if !d.provider.tail || d.unit.next[child] != 0 || strings.HasSuffix(strings.TrimSpace(d.unit.raw(parent)), ";") {
				return int64(0), "discarded"
			}
		default:
			if parent == owner && owner != 0 && (d.provider.tail || n.Kind == "arrow_function" || n.Kind == "lambda") {
				return int64(1), "implicit"
			}
			if d.provider.call(n.Kind) {
				return int64(0), "argument"
			}
			return int64(0), "wrapped"
		}
		child = parent
	}
}

// Lua local declarations take effect after the initializer and expire at
// the end of the enclosing block. Parameters shadow the whole function.
func (d *document) shadowed(k symbol, site int) bool {
	masks := d.masks[k]
	if len(masks) == 0 {
		return false
	}
	if d.unit.file.Lang != "lua" {
		return masks[0] <= site || d.unit.file.Lang == "python"
	}
	for index, mask := range masks {
		if mask > site {
			break
		}
		if index >= MaxCandidates {
			return true
		}
		stmt := d.unit.ancestor(mask, "variable_declaration assignment_statement parameters")
		if stmt < 0 || d.unit.nodes[stmt].Kind == "parameters" {
			return true
		}
		if d.unit.nodes[stmt].End > d.unit.nodes[site].Start {
			continue
		}
		parent := d.unit.nodes[stmt].Parent
		if parent > 0 && d.unit.nodes[parent].Kind == "variable_declaration" {
			stmt = parent
		}
		if d.unit.nodes[stmt].Kind == "variable_declaration" {
			if block := d.unit.ancestor(stmt, "block"); block > 0 && d.unit.nodes[block].End <= d.unit.nodes[site].Start {
				continue
			}
		}
		return true
	}
	return false
}
