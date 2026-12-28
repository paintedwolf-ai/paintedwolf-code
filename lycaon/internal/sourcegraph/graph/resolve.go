package graph

import (
	"context"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func (a *analysis) resolve(ctx context.Context) error {
	if !a.request.bindings() {
		return nil
	}
	a.namespaces()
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

func (d *document) lookup(i int, target string, deferred *pythonExternal) ([]binding, string) {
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
	head, suffix, qualified := strings.Cut(target, ".")
	if d.unit.file.Lang == "move" && qualified {
		module, method, ok := strings.Cut(suffix, ".")
		if ok {
			head += "::" + module
			suffix = method
		}
	}
	for enclosing := d.enclosing[i]; ; enclosing = d.enclosing[enclosing] {
		if d.unit.file.Lang == "python" {
			// An enclosing class is not a closure for a method's free names.
			if enclosing != d.enclosing[i] && d.definitions[enclosing].kind == "class" {
				continue
			}
			if _, wildcard := d.imports[symbol{enclosing, "*"}]; wildcard {
				return nil, "wildcard_import"
			}
		}
		k := symbol{enclosing, head}
		if d.pyWrites[k] || d.shadowed(k, i) {
			return nil, "shadowed_binding"
		}
		local := d.symbols[k]
		if enclosing == 0 && d.unit.file.Lang == "go" && !qualified && d.packageName != "" {
			if _, complete := d.analysis.goPackageOrigins(path.Dir(d.unit.file.Path)); !complete {
				return nil, "incomplete_package"
			}
			local = d.analysis.goFunctions[goFunction{path.Dir(d.unit.file.Path), d.packageName, head}]
		}
		imp, ok := d.imports[k]
		if ok && len(local) > 0 {
			return nil, "conflicting_binding"
		}
		if ok {
			name := imp.name
			if qualified {
				if name != "" {
					return d.lookupChild(imp, i, suffix, deferred)
				}
				name = suffix
			}
			if deferred != nil && !imp.invalid && d.unit.file.Lang == "python" {
				*deferred = pythonExternal{
					target:       externalName{imp.module, name},
					relativeBase: imp.relativeBase,
					packageOnly:  imp.packageOnly,
				}
				return nil, "import_binding"
			}
			if has("javascript typescript", d.unit.file.Lang) {
				return d.analysis.webOrigin(imp, name)
			}
			if d.unit.file.Lang == "python" && (!imp.complete || len(imp.origins) > 1) {
				return nil, "ambiguous_import"
			}
			var found []binding
			for _, origin := range imp.origins {
				for _, b := range origin.doc.symbols[symbol{origin.index, name}] {
					if !b.exported() || origin.index != 0 && !d.static(b) {
						continue
					}
					found = append(found, b)
					if len(found) > MaxCandidates {
						return found, "candidate_overflow"
					}
				}
			}
			if len(found) == 1 && !imp.complete {
				return nil, "ambiguous_import"
			}
			return found, "import_binding"
		}
		if len(local) > 0 {
			if qualified {
				if len(local) != 1 || local[0].kind != "class" {
					return nil, "dynamic_receiver"
				}
				matches := d.symbols[symbol{local[0].index, suffix}]
				if len(matches) == 1 && !d.static(matches[0]) {
					return nil, "dynamic_receiver"
				}
				return matches, "static_member"
			}
			return local, "lexical_binding"
		}
		if enclosing == 0 {
			break
		}
	}
	return nil, "unresolved_target"
}

func (d *document) invoke(i int) {
	n := d.unit.nodes[i]
	target := d.unit.target(i)
	enclosing := d.definitions[d.enclosing[i]]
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
	b := candidates[0]
	returned, use := d.result(i)
	if returned == nil {
		d.gap(i, "calls", "unknown_result_use")
	}
	if d.unit.file.Lang == "circom" && (d.analysis.request["refs"] || d.analysis.request["edges"]) {
		d.component(i, b)
	}
	r := d.analysis
	r.emit("calls", enclosing.qualified, b.qualified, d.unit.file.Path, int64(n.Line), returned, d.ids[i], enclosing.id(), b.id(), int64(n.Column), use, d.unit.file.Lang)
	r.emit("refs", d.ids[i], target, b.id(), enclosing.id(), d.unit.file.Path, int64(n.Line), int64(n.Column), "resolved")
	r.emit("edges", enclosing.id(), b.id(), relation.EdgeInvokes, "proven", d.ids[i])
	r.emit("edges", d.ids[i], b.id(), relation.EdgeResolves, "proven", d.ids[i])
	if d.analysis.request["edges"] || d.analysis.request["arguments"] {
		d.connect(i, b, args)
	}
}

func (d *document) unresolved(i int, name string, options []binding, basis string) {
	r := d.analysis
	n := d.unit.nodes[i]
	reason := basis
	limit := min(len(options), MaxCandidates, d.candidateRemaining)
	d.candidateRemaining -= limit
	bounded := len(options) > 1 && limit == len(options) && basis == "lexical_binding" && d.unit.file.Lang == "ql" && len(r.omissions) == 0
	if len(options) > limit && limit < MaxCandidates {
		reason = "candidate_budget"
		d.gap(i, "call_candidates", reason)
	} else if len(options) > MaxCandidates {
		reason = "candidate_overflow"
		d.gap(i, "call_candidates", reason)
	} else if len(options) > 1 {
		reason = "ambiguous_target"
	} else if len(options) == 1 {
		reason = "unknown_callable"
	}
	r.emit("unresolved_calls", d.ids[i], d.ids[d.enclosing[i]], nullable(name), d.unit.file.Path, int64(n.Line), int64(n.Column), reason, bit(bounded))
	r.emit("refs", d.ids[i], name, nil, d.ids[d.enclosing[i]], d.unit.file.Path, int64(n.Line), int64(n.Column), reason)
	for _, b := range options[:limit] {
		r.emit("call_candidates", d.ids[i], b.id(), basis)
	}
	for _, rel := range []string{"calls", "refs", "edges", "arguments"} {
		d.gap(i, rel, reason)
	}
}

func (d *document) result(i int) (any, string) {
	enclosing := d.enclosing[i]
	for child := i; ; {
		parent := d.unit.nodes[child].Parent
		if parent < 0 {
			return nil, "unknown"
		}
		n := d.unit.nodes[parent]
		switch n.Kind {
		case "let_binding":
			if d.unit.file.Lang == "ocaml" && d.unit.nodes[child].Field == "body" && (parent == enclosing || n.Parent == enclosing) {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "function_definition":
			if d.unit.file.Lang == "r" && d.unit.nodes[child].Field == "body" {
				return int64(1), "implicit"
			}
			if parent == enclosing && d.provider.tail {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "list", "list_lit":
			if d.unit.file.Lang == "clojure" && parent == enclosing && d.unit.next[child] == 0 {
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
			if d.unit.file.Lang == "julia" && parent == enclosing && d.unit.next[child] == 0 {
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
			if parent == enclosing && enclosing != 0 && (d.provider.tail || n.Kind == "arrow_function" || n.Kind == "lambda") {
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
