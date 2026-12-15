package graph

import (
	"context"
	"database/sql/driver"
	"path"
	"strings"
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
		if d.malformed {
			continue
		}
		for i := range d.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.file.Lang == "circom" && d.nodes[i].Kind == "signal_declaration_statement" {
				d.signal(i)
			}
			d.formImport(i)
			d.loadImport(i)
			d.slots(i)
		}
	}
	for _, d := range a.docs {
		if d.malformed {
			continue
		}
		if a.request["edges"] && d.file.Lang == "python" {
			d.versionLimits()
		}
		if a.request["refs"] || a.request["edges"] || d.file.Lang == "proto" && a.request["imports"] {
			structures.resolve(d)
		}
		for i, n := range d.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.file.Lang == "circom" && n.Kind == "member_expression" && (a.request["refs"] || a.request["edges"]) {
				d.wire(i)
			}
			if a.request.calls() && d.callSite(i) {
				d.invoke(i)
			}
			if a.request["edges"] {
				d.flow(i)
			}
		}
	}
	return nil
}

func (d *document) callSite(i int) bool {
	if !d.provider.call(d.nodes[i].Kind) {
		return false
	}
	return d.formSite(i)
}
func (u *unit) target(i int) string {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" {
		return u.dartTarget(i)
	}

	j := u.field(i, "function", "name", "command", "callee", "method", "target")
	if j < 0 && u.first[i] > 0 {
		j = u.first[i]
	}
	target := u.name(j)
	if obj := u.field(i, "object", "receiver"); obj >= 0 && obj != j {
		target = u.name(obj) + "." + target
	}
	return strings.ReplaceAll(target, "::", ".")
}

func (d *document) lookup(i int, target string, deferred *externalName) ([]binding, string) {
	if d.file.Lang == "vue" {
		for p := d.nodes[i].Parent; p > 0; p = d.nodes[p].Parent {
			if d.nodes[p].Field == "scoped_event" {
				return nil, "template_scope"
			}
		}
	}
	if target == "" || strings.ContainsAny(target, "()[]{}$?!* '") {
		return nil, "dynamic_dispatch"
	}
	target, valid := d.formLookup(i, target)
	if !valid {
		return nil, "dynamic_receiver"
	}
	head, suffix, qualified := strings.Cut(target, ".")
	if d.file.Lang == "move" && qualified {
		module, method, ok := strings.Cut(suffix, ".")
		if ok {
			head += "::" + module
			suffix = method
		}
	}
	for owner := d.owner[i]; ; owner = d.owner[owner] {
		if d.file.Lang == "python" {
			// An enclosing class is not a closure for a method's free names.
			if owner != d.owner[i] && d.definitions[owner].kind == "class" {
				continue
			}
			if _, wildcard := d.imports[symbol{owner, "*"}]; wildcard {
				return nil, "wildcard_import"
			}
		}
		k := symbol{owner, head}
		if d.shadowed(k, i) {
			return nil, "shadowed_binding"
		}
		local := d.symbols[k]
		if owner == 0 && d.file.Lang == "go" && !qualified && d.packageName != "" {
			if d.analysis.incomplete || d.analysis.missingModules[namespace{"go", d.module}] {
				return nil, "incomplete_package"
			}
			local = d.analysis.goFunctions[goFunction{path.Dir(d.file.Path), d.packageName, head}]
		}
		imp, ok := d.imports[k]
		if ok && len(local) > 0 {
			return nil, "conflicting_binding"
		}
		if ok {
			name := imp.name
			if qualified {
				if name != "" {
					return nil, "dynamic_receiver"
				}
				name = suffix
			}
			if deferred != nil && !imp.invalid && d.file.Lang == "python" {
				*deferred = externalName{imp.module, name}
				return nil, "import_binding"
			}
			if d.file.Lang == "python" && (d.analysis.incomplete || len(imp.origins) > 1 || d.analysis.missingModules[namespace{d.file.Lang, imp.module}]) {
				return nil, "ambiguous_import"
			}
			if has("javascript typescript", d.file.Lang) {
				return webOrigin(imp, name)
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
		if owner == 0 {
			break
		}
	}
	return nil, "unresolved_target"
}

func (d *document) invoke(i int) {
	n := d.nodes[i]
	target := d.target(i)
	owner := d.definitions[d.owner[i]]
	args := d.args(i)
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
	if d.file.Lang == "circom" && (d.analysis.request["refs"] || d.analysis.request["edges"]) {
		d.component(i, b)
	}
	r := d.analysis
	r.emit("calls", owner.qualified, b.qualified, d.file.Path, int64(n.Line), returned, d.ids[i], owner.id(), b.id(), int64(n.Column), use, d.file.Lang)
	r.emit("refs", d.ids[i], target, b.id(), owner.id(), d.file.Path, int64(n.Line), int64(n.Column), "resolved")
	r.emit("edges", owner.id(), b.id(), "invokes", "proven", d.ids[i])
	r.emit("edges", d.ids[i], b.id(), "resolves", "proven", d.ids[i])
	if d.analysis.request["edges"] || d.analysis.request["arguments"] {
		d.connect(i, b, args)
	}
}

func (d *document) unresolved(i int, name string, options []binding, basis string) {
	r := d.analysis
	n := d.nodes[i]
	reason := basis
	limit := min(len(options), MaxCandidates, d.candidateRemaining)
	d.candidateRemaining -= limit
	bounded := len(options) > 1 && limit == len(options) && basis == "lexical_binding" && d.file.Lang == "ql" && len(r.omissions) == 0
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
	r.emit("unresolved_calls", d.ids[i], d.ids[d.owner[i]], nullable(name), d.file.Path, int64(n.Line), int64(n.Column), reason, bit(bounded))
	r.emit("refs", d.ids[i], name, nil, d.ids[d.owner[i]], d.file.Path, int64(n.Line), int64(n.Column), reason)
	for _, b := range options[:limit] {
		r.emit("call_candidates", d.ids[i], b.id(), basis)
	}
	for _, rel := range []string{"calls", "refs", "edges", "arguments"} {
		d.gap(i, rel, reason)
	}
}

func (d *document) result(i int) (driver.Value, string) {
	owner := d.owner[i]
	for child := i; ; {
		parent := d.nodes[child].Parent
		if parent < 0 {
			return nil, "unknown"
		}
		n := d.nodes[parent]
		switch n.Kind {
		case "let_binding":
			if d.file.Lang == "ocaml" && d.nodes[child].Field == "body" && (parent == owner || n.Parent == owner) {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "function_definition":
			if d.file.Lang == "r" && d.nodes[child].Field == "body" {
				return int64(1), "implicit"
			}
			if parent == owner && d.provider.tail {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "list", "list_lit":
			if d.file.Lang == "clojure" && parent == owner && d.next[child] == 0 {
				return int64(1), "implicit"
			}
			if d.file.Lang == "scheme" && d.raw(d.first[parent]) == "letrec" && d.next[child] == 0 {
				return int64(1), "implicit"
			}
			return int64(0), "wrapped"
		case "parenthesized_expression", "expression_list", "arguments_list", "expression":
			if d.next[child] != 0 || d.first[parent] != child {
				return int64(0), "wrapped"
			}
		case "return_statement", "return_expression", "return", "arrow_expression_clause":
			return int64(1), "return"
		case "await", "await_expression":
			return int64(0), "awaited"
		case "assignment", "assignment_expression", "short_var_declaration", "variable_declarator", "assignment_statement":
			if d.file.Lang == "julia" && parent == owner && d.next[child] == 0 {
				return int64(1), "implicit"
			}
			return int64(0), "assigned"
		case "argument_list", "arguments", "argument", "value_arguments", "value_argument":
			return int64(0), "argument"
		case "block", "body_statement", "expression_statement", "statements", "function_body", "do_block":
			if n.Kind == "function_body" && has("kotlin dart", d.file.Lang) && strings.HasPrefix(strings.TrimSpace(d.raw(parent)), "=") {
				return int64(1), "implicit"
			}
			if !d.provider.tail || d.next[child] != 0 || strings.HasSuffix(strings.TrimSpace(d.raw(parent)), ";") {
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
	if d.file.Lang != "lua" {
		return masks[0] <= site || d.file.Lang == "python"
	}
	for index, mask := range masks {
		if mask > site {
			break
		}
		if index >= MaxCandidates {
			return true
		}
		stmt := d.ancestor(mask, "variable_declaration assignment_statement parameters")
		if stmt < 0 || d.nodes[stmt].Kind == "parameters" {
			return true
		}
		if d.nodes[stmt].End > d.nodes[site].Start {
			continue
		}
		parent := d.nodes[stmt].Parent
		if parent > 0 && d.nodes[parent].Kind == "variable_declaration" {
			stmt = parent
		}
		if d.nodes[stmt].Kind == "variable_declaration" {
			if block := d.ancestor(stmt, "block"); block > 0 && d.nodes[block].End <= d.nodes[site].Start {
				continue
			}
		}
		return true
	}
	return false
}
