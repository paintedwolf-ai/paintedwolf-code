package graph

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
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
		for i := range d.unit.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.unit.fault(i) {
				continue
			}
			if d.unit.file.Lang == "circom" && d.unit.nodes[i].Kind == "signal_declaration_statement" {
				d.circuit.signal(i)
			}
			formImport(d, i)
			loadImport(d, i)
			d.slots(i)
		}
		a.writes.include(a.layout, d.unit.file, modifiedModules(d))
		d.finalizeExports()
	}
	for _, d := range a.docs {
		pass := flowPass{doc: d}
		if a.request["edges"] && d.unit.file.Lang == "python" && !d.unit.malformed {
			pass.versionLimits()
		}
		if !d.unit.malformed && (a.request["refs"] || a.request["edges"] || d.unit.file.Lang == "proto" && a.request["imports"]) {
			structures.resolve(d)
		}
		for i, n := range d.unit.nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.unit.file.Lang == "circom" && n.Kind == "member_expression" && !d.unit.malformed && (a.request["refs"] || a.request["edges"]) {
				d.circuit.wire(i)
			}
			if a.request.calls() && d.callSite(i) {
				d.invoke(i)
			}
			if a.request["edges"] && !d.unit.malformed {
				pass.flow(i)
			}
		}
	}
	a.emitExports()
	return nil
}

func (d *document) callSite(i int) bool {
	if !d.provider.call(d.unit.nodes[i].Kind) || !d.unit.recognizedCall(i) {
		return false
	}
	if _, def := d.definitions[i]; def {
		return false
	}
	return forms(d.unit).site(i)
}
func isLiteralNode(kind string) bool {
	return has("string string_literal interpreted_string_literal raw_string_literal template_string concatenated_string string_content char_literal character_literal bytes number integer float integer_literal float_literal", kind)
}

func (u *unit) target(i int) string {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" {
		return dartTarget(u, i)
	}

	j := u.callee(i)
	if j >= 0 && isLiteralNode(u.nodes[j].Kind) {
		return ""
	}
	target := strings.TrimPrefix(u.name(j), "new ")
	if u.nodes[i].Kind == "macrocall_expression" {
		target = strings.TrimPrefix(target, "@")
		if _, module := macroCallee(u, i); module > 0 && !isLiteralNode(u.nodes[module].Kind) {
			target = u.name(module) + "." + target
		}
	}
	if obj := u.field(i, "object", "receiver"); obj >= 0 && obj != j && !isLiteralNode(u.nodes[obj].Kind) {
		target = u.name(obj) + "." + target
	}
	switch u.file.Lang {
	case "apex", "c_sharp", "cairo", "cpp", "java", "rust":
		target = withoutArguments(target, '<', '>')
	case "scala":
		target = withoutArguments(target, '[', ']')
	case "solidity":
		target = withoutArguments(target, '{', '}')
	}
	return strings.ReplaceAll(target, "::", ".")
}

// constructs reports a call that creates an object of a type. JavaScript is
// left out: its classes and functions share one namespace, so the name of the
// type binds as any other callee does.
func (u *unit) constructs(i int) bool {
	if has(webLanguages, u.file.Lang) {
		return false
	}
	const kinds = "object_creation_expression new_expression instance_expression"
	if has(kinds, u.nodes[i].Kind) {
		return true
	}
	if u.file.Lang == "groovy" {
		p := u.nodes[i].Parent
		return p > 0 && u.nodes[p].Kind == "unary_op" && strings.HasPrefix(u.raw(p), "new ")
	}
	j := u.callee(i)
	for j > 0 && u.nodes[j].Kind == "expression" {
		j = u.first[j]
	}
	return j > 0 && has(kinds, u.nodes[j].Kind)
}

// withoutArguments drops the bracketed arguments written after a callee's
// name, as the type arguments of parse::<u64>.
func withoutArguments(target string, open, closing byte) string {
	if !strings.HasSuffix(target, string(closing)) {
		return target
	}
	depth := 0
	for i := len(target) - 1; i >= 0; i-- {
		switch target[i] {
		case closing:
			depth++
		case open:
			if depth--; depth == 0 {
				return strings.TrimSpace(strings.TrimSuffix(target[:i], "::"))
			}
		}
	}
	return target
}

// callee is the node naming what a call invokes, or -1. A Dart argument
// selector follows its callee instead of containing it.
func (u *unit) callee(i int) int {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" {
		return -1
	}
	if u.nodes[i].Kind == "macrocall_expression" {
		j, _ := macroCallee(u, i)
		return j
	}
	j := u.field(i, "function", "name", "command", "callee", "method", "target", "command_name", "constructor", "type", "macro")
	if j < 0 && u.first[i] > 0 {
		j = u.first[i]
	}
	return j
}

// lookup binds target within its own file. A target other files decide is left
// in c.deferred for bindDeferred.
func (d *document) lookup(i int, target string, c *callReference) ([]decl, relation.UnresolvedCallReason) {
	if d.unit.file.Lang == "vue" {
		for p := d.unit.nodes[i].Parent; p > 0; p = d.unit.nodes[p].Parent {
			if d.unit.nodes[p].Field == "scoped_event" {
				return nil, relation.ReasonTemplateScope
			}
		}
	}
	if target == "" || d.unit.invokesReceiver(i) || d.unit.computed(d.unit.callee(i)) {
		return nil, relation.ReasonDynamicDispatch
	}
	target, valid := d.formLookup(i, target)
	if !valid {
		return nil, relation.ReasonDynamicReceiver
	}
	if d.unit.file.Lang == "commonlisp" && forms(d.unit).lispLocalFunction(i, target) {
		return nil, relation.ReasonShadowedBinding
	}
	runs := d.runs(i)
	head, suffix, qualified := strings.Cut(target, ".")
	if d.unit.file.Lang == "move" && qualified {
		module, method, ok := strings.Cut(suffix, ".")
		if ok {
			head += "::" + module
			suffix = method
		}
	}
	for f := range d.frames(i) {
		if f.open() {
			return nil, relation.ReasonWildcardImport
		}
		web := has(webLanguages, d.unit.file.Lang)
		if f.unsettled(head) {
			return nil, relation.ReasonAmbiguousTarget
		}
		if d.pyWrites[symbol{f.owner, head}] || runs == callform.Function && f.shadowed(head, i) {
			return nil, relation.ReasonShadowedBinding
		}
		local := f.declared(head)
		if web {
			local = slices.DeleteFunc(slices.Clone(local), func(b binding) bool { return b.kind == "tag" || !webVisible(d.unit, b.index, i) })
		}
		if !qualified {
			local = d.visible(i, runs, local)
		}
		if f.owner == 0 && d.unit.file.Lang == "go" && !qualified && d.packageName != "" {
			if imp, ok := f.imported(head); ok {
				if len(local) > 0 {
					return nil, relation.ReasonConflictingBinding
				}
				return d.lookupImport(imp, i, "", false, c)
			}
			c.deferred = deferredRef{
				kind: deferGoPackage,
				lang: "go",
				dir:  path.Dir(d.unit.file.Path),
				pkg:  d.packageName,
				name: head,
			}
			return nil, relation.ReasonLexicalBinding
		}
		imp, ok := f.imported(head)
		if !qualified && (ok || slices.ContainsFunc(local, func(b binding) bool { return b.kind != callform.Macro })) && (bases{d}).inherits(i, f.owner, head) {
			return nil, relation.ReasonAmbiguousTarget
		}
		if ok && len(local) > 0 {
			return nil, relation.ReasonConflictingBinding
		}
		if ok {
			return d.lookupImport(imp, i, suffix, qualified, c)
		}
		if len(local) > 0 {
			if qualified {
				if declaresFile(d.unit, local[0].index) {
					return lookupCratePath(d, i, target, c)
				}
				if len(local) != 1 || !local[0].container() {
					return nil, relation.ReasonDynamicReceiver
				}
				matches := d.visible(i, runs, d.symbols[symbol{local[0].index, suffix}])
				if len(matches) == 1 && !d.decls[matches[0].index].static {
					return nil, relation.ReasonDynamicReceiver
				}
				return declsFor(d, matches), relation.ReasonStaticMember
			}
			return declsFor(d, local), relation.ReasonLexicalBinding
		}
	}
	if d.unit.file.Lang == "go" && qualified && len(d.links.goImports) > 0 {
		c.deferred = deferredRef{kind: deferGoImport, lang: "go", pkg: head, name: suffix}
		return nil, relation.ReasonImportBinding
	}
	if qualified && d.usesModulePaths() {
		return lookupCratePath(d, i, target, c)
	}
	if runs != callform.Function {
		c.deferred = deferredRef{kind: deferNamed, runs: runs, lang: d.unit.file.Lang, relative: !qualified, name: target}
		if qualified {
			// Textual scope holds only names written without a path.
			c.deferred.name = target[strings.LastIndexByte(target, '.')+1:]
		}
	}
	return nil, undeclared(runs)
}

func (d *document) caller() caller {
	return caller{path: d.unit.file.Path, module: d.module, goImports: d.links.goImports}
}

func declsFor(d *document, list []binding) []decl {
	out := make([]decl, 0, len(list))
	for _, b := range list {
		out = append(out, d.decls[b.index])
	}
	return out
}

func (d *document) lookupImport(imp imported, i int, suffix string, qualified bool, c *callReference) ([]decl, relation.UnresolvedCallReason) {
	if has(webLanguages, d.unit.file.Lang) && !qualified && imp.name == "" {
		// Only the value of module.exports can be called by the module's name.
		imp.name = webDefault
	}
	c.through, c.member = imp.node, cmp.Or(imp.name, firstSegment(suffix))
	if runs := d.runs(i); imp.invalid && callform.Apart(d.unit.file.Lang, runs) {
		name := imp.name
		if qualified {
			name = suffix[strings.LastIndexByte(suffix, '.')+1:]
		}
		c.deferred = deferredRef{kind: deferNamed, runs: runs, lang: d.unit.file.Lang, name: name}
		return nil, undeclared(runs)
	}
	if imp.invalid {
		if has(webLanguages, d.unit.file.Lang) {
			return nil, relation.ReasonAmbiguousModule
		}
		return nil, relation.ReasonImportBinding
	}
	if imp.counted && elixirArity(d.unit, i, d.unit.args(i)) != imp.arity {
		return nil, relation.ReasonImportBinding
	}
	name := imp.name
	if qualified {
		if name != "" && !d.usesModulePaths() {
			return lookupPythonChild(d, imp, i, suffix, c)
		}
		name = suffix
	}
	if d.usesModulePaths() {
		return d.lookupPath(imp, d.runs(i), name, qualified, c)
	}
	if d.unit.file.Lang == "go" {
		if qualified {
			c.deferred = deferredRef{kind: deferGoImport, lang: "go", module: imp.module, name: name}
		}
		return nil, relation.ReasonImportBinding
	}
	c.deferred = deferredRef{kind: deferImport, runs: d.runs(i), lang: importLang(d.unit.file), module: imp.module, name: name}
	return nil, relation.ReasonImportBinding
}

// usesModulePaths reports a language whose import names one path that can be
// a module, a member of its parent module, or both.
func (d *document) usesModulePaths() bool { return has(crateLanguages, d.unit.file.Lang) }

// lookupPath takes the meaning of an imported path from its use: alias::name
// needs the path to be a module, and alias() needs it to be a member.
func (d *document) lookupPath(imp imported, runs, name string, qualified bool, c *callReference) ([]decl, relation.UnresolvedCallReason) {
	full := imp.module
	if imp.name != "" {
		full += "." + imp.name
	}
	ref := deferredRef{kind: deferModulePath, relative: !qualified, runs: runs, lang: d.unit.file.Lang, module: full, name: name}
	if !qualified {
		cut := strings.LastIndexByte(full, '.')
		if cut < 0 {
			return nil, relation.ReasonImportBinding
		}
		ref.module, ref.name = full[:cut], full[cut+1:]
	}
	matched := localModule(d, ref.module)
	if matched == nil {
		c.deferred = ref
		return nil, relation.ReasonImportBinding
	}
	return importedMember(d.analysis.origins, d.analysis.noteLeftOut, ref.lang, ref.runs, matched, certain, "", ref.name)
}

// callReference is what a call site names, as its own file reads it. When
// deferred is set, bindDeferred supplies the options instead.
type callReference struct {
	target   string
	args     []int
	options  []decl
	basis    relation.UnresolvedCallReason
	deferred deferredRef
	// through is the import that the target begins with, or -1, and member the
	// export it reaches there.
	through int
	member  string
}

func firstSegment(name string) string {
	name, _, _ = strings.Cut(name, ".")
	return name
}

func (d *document) callReference(i int) callReference { return d.settle(i, d.readReference(i)) }

// readReference is a call site as the readable part of its file has it.
func (d *document) readReference(i int) callReference {
	c := callReference{target: d.unit.target(i), args: d.unit.args(i), through: -1}
	if d.unit.constructs(i) {
		c.basis = relation.ReasonConstructorCall
		return c
	}
	recv, member := d.unit.receiver(i)
	if recv >= 0 && member >= 0 && has(memberSyntax[d.unit.file.Lang].invocations, d.unit.nodes[i].Kind) {
		c.target = d.unit.name(recv) + "." + d.unit.name(member)
	}
	if recv >= 0 && d.dynamicReceiver(i, recv) {
		c.basis = relation.ReasonDynamicReceiver
		return c
	}
	c.options, c.basis = d.lookup(i, c.target, &c)
	if c.deferred.kind != deferNone {
		c.deferred.args = d.unit.argShape(i, c.args)
	} else {
		c.options = d.narrow(i, c.options, c.args)
	}
	return c
}

func (d *document) invoke(i int) {
	n := d.unit.nodes[i]
	owner := d.definitions[d.owner[i]]
	at := callPlace{file: d.unit.file, id: d.ids[i], node: n, owner: d.decls[d.owner[i]]}
	site := d.callReference(i)
	target, candidates, basis := site.target, site.options, site.basis
	if site.deferred.kind != deferNone {
		candidates, basis = bindDeferred(d.analysis.origins, d.analysis.noteLeftOut, d.caller(), site.deferred)
	}
	if !proven(candidates, basis) {
		d.unresolved(i, site, candidates, basis)
		return
	}
	dec := candidates[0]
	returned, use := d.result(i)
	if d.unit.file.Lang == "circom" && (d.analysis.request["refs"] || d.analysis.request["edges"]) {
		if b, ok := d.analysis.bindingOf(dec); ok {
			d.circuit.component(i, b)
		}
	}
	r := d.analysis
	r.bound(at, dec, returned, use)
	r.emit("refs", d.ids[i], target, dec.id, owner.id(), d.unit.file.Path, int64(n.Line), int64(n.Column), "resolved")
	r.emit("edges", owner.id(), dec.id, relation.EdgeInvokes, "proven", d.ids[i])
	r.emit("edges", d.ids[i], dec.id, relation.EdgeResolves, "proven", d.ids[i])
	if d.analysis.request["edges"] || d.analysis.request["arguments"] {
		fixed, complete := d.mappedArgs(i, dec, site.args)
		if b, ok := d.analysis.bindingOf(dec); ok {
			d.connect(i, b, site.args, fixed, complete)
		}
	}
}

// classifyUnresolved maps an unresolved call site's candidate option count and
// basis to its canonical resolution reason. Both full-document resolution and
// file-summary projection share this single owner.
func classifyUnresolved(optionCount int, basis relation.UnresolvedCallReason) relation.UnresolvedCallReason {
	switch {
	case optionCount > MaxCandidates:
		return relation.ReasonCandidateOverflow
	case namedOnly(basis):
		return basis
	case optionCount > 1:
		return relation.ReasonAmbiguousTarget
	case optionCount == 1:
		return relation.ReasonUnknownCallable
	default:
		return basis
	}
}

// callPlace is where a call is written.
type callPlace struct {
	file  File
	id    string
	node  Node
	owner decl
}

func (a *analysis) gapAt(at callPlace, rel, reason string) {
	a.gap(at.file, rel, reason, "resolution", int64(at.node.Line), int64(at.node.Column), at.id)
}

// bound records a call that runs one declaration.
func (a *analysis) bound(at callPlace, dec decl, returned any, use string) {
	if returned == nil {
		a.gapAt(at, "calls", "unknown_result_use")
	}
	a.emit("calls", at.owner.qualified, dec.qualified, at.file.Path, int64(at.node.Line), returned, at.id, at.owner.id, dec.id, int64(at.node.Column), use, at.file.Lang)
}

// An unaliased Go import gets its name from the package it resolves to.
// A package-level declaration can shadow the apparent qualifier.
func goRoute(o origins, from caller, ref deferredRef, declares func(string) bool) (through int, qualifier, member string) {
	if i := goImportNamed(o, from, ref.pkg); i >= 0 {
		return i, "", firstSegment(ref.name)
	}
	if declares(ref.pkg) {
		return -1, "", ""
	}
	return -1, ref.pkg, firstSegment(ref.name)
}

func (d *document) unresolved(i int, site callReference, options []decl, basis relation.UnresolvedCallReason) {
	at := callPlace{file: d.unit.file, id: d.ids[i], node: d.unit.nodes[i], owner: d.decls[d.owner[i]]}
	through, qualifier, member := site.through, "", site.member
	if ref := site.deferred; ref.kind == deferGoImport && ref.module == "" {
		through, qualifier, member = goRoute(d.analysis.origins, d.caller(), ref, func(name string) bool {
			return goPackageDeclares(d, name)
		})
	}
	d.analysis.leaveOpen(at, site.target, options, basis, &d.candidateRemaining, d.id(through), qualifier, member)
}

// leaveOpen records a call that no declaration is proven for. remaining is how
// many options the file's calls may still list.
func (a *analysis) leaveOpen(at callPlace, name string, options []decl, basis relation.UnresolvedCallReason, remaining *int, through any, qualifier, member string) {
	limit := min(len(options), MaxCandidates, *remaining)
	*remaining -= limit
	bounded := len(options) > 1 && limit == len(options) && basis == relation.ReasonLexicalBinding && at.file.Lang == "ql" && len(a.omissions) == 0
	reason := classifyUnresolved(len(options), basis)
	if len(options) > limit && limit < MaxCandidates {
		reason = relation.ReasonCandidateBudget
		a.gapAt(at, "call_candidates", string(reason))
	} else if reason == relation.ReasonCandidateOverflow {
		a.gapAt(at, "call_candidates", string(reason))
	}
	line, col := int64(at.node.Line), int64(at.node.Column)
	a.emit("unresolved_calls", at.id, at.owner.id, nullable(name), at.file.Path, line, col, string(reason), bit(bounded), through, nullable(qualifier), nullable(member))
	a.emit("refs", at.id, name, nil, at.owner.id, at.file.Path, line, col, string(reason))
	for _, dec := range options[:limit] {
		a.emit("call_candidates", at.id, dec.id, string(basis))
	}
	for _, rel := range []string{"calls", "refs", "edges", "arguments"} {
		a.gapAt(at, rel, string(reason))
	}
}

func (d *document) result(i int) (any, string) {
	if d.runs(i) == callform.Event {
		return int64(0), "discarded"
	}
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
func (f frame) shadowed(name string, site int) bool {
	d, masks := f.doc, f.writes(name)
	if len(masks) == 0 {
		return false
	}
	if d.unit.file.Lang == "go" {
		return goShadowed(d.unit, masks, site)
	}
	if has(webLanguages, d.unit.file.Lang) {
		return webShadowed(d.unit, masks, site)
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
