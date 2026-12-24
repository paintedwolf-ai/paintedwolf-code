package repomap

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/odvcencio/gotreesitter"
)

// CallableFact captures a callable declaration's exact CST header and body
// identities for write-time signature and body-change attribution.
type CallableFact struct {
	Kind       string // "function", "method", "constructor"
	Name       string // original display spelling
	Scope      string // enclosing lexical scope (e.g. "Engine", "M.Inner", "")
	NameLine   int    // 1-based start line of name
	FirstLine  int    // 1-based inclusive start line of declaration (including decorators)
	LastLine   int    // 1-based inclusive end line of declaration
	StartByte  int
	EndByte    int
	HeaderHash string // SHA-256 of CST tokens outside body (incl. semantic decorators, excl. comments/layout)
	BodyHash   string // SHA-256 of CST tokens inside body (excl. comments/layout)
}

var callableDefinitionKinds = map[string]bool{
	"function":    true,
	"method":      true,
	"constructor": true,
}

var scopeContainerKinds = map[string]bool{
	"class_declaration":     true,
	"class_definition":      true,
	"class_specifier":       true,
	"class_statement":       true,
	"class":                 true,
	"struct_specifier":      true,
	"struct_item":           true,
	"struct_definition":     true,
	"struct_declaration":    true,
	"impl_item":             true,
	"trait_item":            true,
	"trait_definition":      true,
	"trait_declaration":     true,
	"interface_declaration": true,
	"protocol_declaration":  true,
	"object_declaration":    true,
	"object_definition":     true,
	"module_definition":     true,
	"module":                true,
	"namespace_definition":  true,
	"contract_declaration":  true,
	"library_declaration":   true,
	"template_definition":   true,
	"dataclass":             true,
	"function_declaration":  true,
	"function_definition":   true,
	"method_declaration":    true,
	"method_definition":     true,
	"function_item":         true,
}

type callableWalk struct {
	walk   *treeWalk
	scopes map[*gotreesitter.Node]string // names of the containers already read
}

type callableBoundary struct {
	headerRoot  *gotreesitter.Node
	prefixNodes []*gotreesitter.Node
	bodyRoot    *gotreesitter.Node
	bodyStart   int
	bodyEnd     int
	scopeNode   *gotreesitter.Node
}

// extractCallableFacts builds header and body CST fingerprints for every
// unambiguous callable declaration in tree, including named expression bodies.
func extractCallableFacts(t *treeWalk, root *gotreesitter.Node, defs []DefinitionSpan) []CallableFact {
	if !filekind.IsCallableLanguage(t.name) || root == nil {
		return nil
	}
	w := callableWalk{walk: t, scopes: map[*gotreesitter.Node]string{}}
	nodes := w.walk.bySpan(root)
	var out []CallableFact
	type spanKey struct {
		start int
		end   int
	}
	seen := make(map[spanKey]struct{})

	for _, def := range defs {
		if w.walk.ended() {
			return nil
		}
		if !callableDefinitionKinds[def.Kind] || strings.TrimSpace(def.Name) == "" {
			continue
		}
		startU32, okStart := intToUint32(def.StartByte)
		endU32, okEnd := intToUint32(def.EndByte)
		if !okStart || !okEnd || endU32 <= startU32 {
			continue
		}
		node := nodes[nodeSpan{startU32, endU32}]
		if node == nil || node.HasError() {
			continue
		}
		b, ok := w.boundary(node)
		if !ok {
			continue
		}
		fact, ok := w.fact(def.Kind, def.Name, def.NameLine, b)
		if !ok {
			continue
		}
		seen[spanKey{start: fact.StartByte, end: fact.EndByte}] = struct{}{}
		out = append(out, fact)
	}

	// Capture named expression-body callables (e.g. JS/TS/TSX named arrows and
	// Python named lambdas) without changing published outline identities.
	for _, fact := range w.namedExpressions(root) {
		k := spanKey{start: fact.StartByte, end: fact.EndByte}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, fact)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].StartByte != out[j].StartByte {
			return out[i].StartByte < out[j].StartByte
		}
		if out[i].EndByte != out[j].EndByte {
			return out[i].EndByte < out[j].EndByte
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func intToUint32(v int) (uint32, bool) {
	if v < 0 || v > math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}

func (w callableWalk) fact(kind, name string, nameLine int, b callableBoundary) (CallableFact, bool) {
	if b.headerRoot == nil || b.headerRoot.HasError() || b.bodyEnd <= b.bodyStart {
		return CallableFact{}, false
	}
	if b.bodyRoot != nil {
		if b.bodyRoot.HasError() {
			return CallableFact{}, false
		}
	} else if b.bodyStart < int(b.headerRoot.StartByte()) || b.bodyEnd > int(b.headerRoot.EndByte()) {
		return CallableFact{}, false
	}

	headerHash := w.hashExcluding(b.headerRoot, b.prefixNodes, b.bodyStart, b.bodyEnd)
	bodyTarget := b.headerRoot
	if b.bodyRoot != nil {
		bodyTarget = b.bodyRoot
	}
	bodyHash := w.hashWithin(bodyTarget, b.bodyStart, b.bodyEnd)
	if headerHash == "" || bodyHash == "" {
		return CallableFact{}, false
	}

	startByte := int(b.headerRoot.StartByte())
	startRow := int(b.headerRoot.StartPoint().Row)
	for _, pre := range b.prefixNodes {
		if int(pre.StartByte()) < startByte {
			startByte = int(pre.StartByte())
			startRow = int(pre.StartPoint().Row)
		}
	}
	endNode := b.headerRoot
	if b.bodyRoot != nil && int(b.bodyRoot.EndByte()) > int(endNode.EndByte()) {
		endNode = b.bodyRoot
	}
	endByte := int(endNode.EndByte())
	endPt := endNode.EndPoint()
	firstLine, lastLine := InclusiveLineSpan(startByte, endByte, startRow, int(endPt.Row), int(endPt.Column))

	scopeNode := b.scopeNode
	if scopeNode == nil {
		scopeNode = b.headerRoot
	}
	return CallableFact{
		Kind:       kind,
		Name:       name,
		Scope:      w.enclosingScope(scopeNode),
		NameLine:   nameLine,
		FirstLine:  firstLine,
		LastLine:   lastLine,
		StartByte:  startByte,
		EndByte:    endByte,
		HeaderHash: headerHash,
		BodyHash:   bodyHash,
	}, true
}

// resolveCallableBoundary finds the exact declaration node (including wrapping
// semantic decorators), any preceding semantic attribute siblings, and the
// unambiguous byte range [bodyStart, bodyEnd) of its callable body.
func (w callableWalk) boundary(node *gotreesitter.Node) (callableBoundary, bool) {
	lang := w.walk.lang
	declNode := node
	var prefixNodes []*gotreesitter.Node

	// Wrap Python / TypeScript / JavaScript decorated definitions so semantic
	// decorators are part of the header identity.
	if parent := declNode.Parent(); parent != nil {
		switch parent.Type(lang) {
		case "decorated_definition":
			declNode = parent
		case "export_statement":
			prefixNodes = append(prefixNodes, w.leadingDecorators(parent, declNode)...)
		}
	}
	// Collect contiguous preceding Rust attribute_item siblings.
	if w.walk.name == "rust" {
		prefixNodes = append(prefixNodes, w.precedingOfKinds(declNode, "attribute_item")...)
	}

	// Dart: function_signature / getter_signature / constructor_signature (or
	// its wrapping method_signature inside a class_body) is paired with its
	// immediately following sibling function_body.
	if w.walk.name == "dart" {
		nt := node.Type(lang)
		if nt == "function_signature" || nt == "getter_signature" || nt == "constructor_signature" {
			sigNode := node
			if p := node.Parent(); p != nil && p.Type(lang) == "method_signature" {
				sigNode = p
			}
			body := w.walk.nextNamed(sigNode)
			if body == nil || body.Type(lang) != "function_body" || body.HasError() {
				return callableBoundary{}, false
			}
			prefixNodes = append(prefixNodes, w.precedingOfKinds(sigNode, "annotation", "metadata")...)
			return callableBoundary{
				headerRoot:  sigNode,
				prefixNodes: prefixNodes,
				bodyRoot:    body,
				bodyStart:   int(body.StartByte()),
				bodyEnd:     int(body.EndByte()),
				scopeNode:   sigNode,
			}, true
		}
	}

	bodyStart, bodyEnd, ok := findBodySpan(w.walk, node)
	if !ok {
		return callableBoundary{}, false
	}
	return callableBoundary{
		headerRoot:  declNode,
		prefixNodes: prefixNodes,
		bodyStart:   bodyStart,
		bodyEnd:     bodyEnd,
		scopeNode:   declNode,
	}, true
}

func (w callableWalk) leadingDecorators(parent, decl *gotreesitter.Node) []*gotreesitter.Node {
	var out []*gotreesitter.Node
	for c := range w.walk.named(parent) {
		if c == decl {
			break
		}
		if c.Type(w.walk.lang) == "decorator" {
			out = append(out, c)
		}
	}
	return out
}

func (w callableWalk) precedingOfKinds(decl *gotreesitter.Node, kinds ...string) []*gotreesitter.Node {
	var out []*gotreesitter.Node
	for sibling := range w.walk.before(decl) {
		if !slices.Contains(kinds, sibling.Type(w.walk.lang)) {
			break
		}
		out = append(out, sibling)
	}
	slices.Reverse(out)
	return out
}

// namedExpressions captures named expression-bodied callables such as
// JS/TS/TSX variable- or field-bound arrow functions and Python named lambdas.
func (w callableWalk) namedExpressions(root *gotreesitter.Node) []CallableFact {
	lang, src := w.walk.lang, w.walk.src
	var out []CallableFact
	switch w.walk.name {
	case "javascript", "typescript", "tsx":
		var walk func(n *gotreesitter.Node)
		walk = func(n *gotreesitter.Node) {
			if n == nil || !n.IsNamed() || n.HasError() && n.IsError() {
				return
			}
			nt := n.Type(lang)
			if nt == "variable_declarator" || nt == "public_field_definition" || nt == "field_definition" {
				nameNode := n.ChildByFieldName("name", lang)
				valNode := n.ChildByFieldName("value", lang)
				if nameNode != nil && valNode != nil {
					vt := valNode.Type(lang)
					if vt == "arrow_function" || vt == "function_expression" {
						if body := valNode.ChildByFieldName("body", lang); body != nil {
							name := strings.TrimSpace(nameNode.Text(src))
							if name != "" {
								headerRoot := n
								if nt == "variable_declarator" {
									if p := n.Parent(); p != nil && (p.Type(lang) == "lexical_declaration" || p.Type(lang) == "variable_declaration") && len(w.walk.firstNamed(p, 2)) == 1 {
										headerRoot = p
									}
								}
								kind := "function"
								if nt != "variable_declarator" {
									kind = "method"
								}
								b := callableBoundary{
									headerRoot: headerRoot,
									bodyStart:  int(body.StartByte()),
									bodyEnd:    int(body.EndByte()),
									scopeNode:  headerRoot,
								}
								if fact, ok := w.fact(kind, name, int(nameNode.StartPoint().Row)+1, b); ok {
									out = append(out, fact)
								}
							}
						}
					}
				}
			}
			for child := range w.walk.named(n) {
				walk(child)
			}
		}
		walk(root)
	case "python":
		var walk func(n *gotreesitter.Node)
		walk = func(n *gotreesitter.Node) {
			if n == nil || !n.IsNamed() || n.HasError() && n.IsError() {
				return
			}
			if n.Type(lang) == "assignment" {
				left := n.ChildByFieldName("left", lang)
				right := n.ChildByFieldName("right", lang)
				if left != nil && left.Type(lang) == "identifier" && right != nil && right.Type(lang) == "lambda" {
					if body := right.ChildByFieldName("body", lang); body != nil {
						if name := strings.TrimSpace(left.Text(src)); name != "" {
							b := callableBoundary{
								headerRoot: n,
								bodyStart:  int(body.StartByte()),
								bodyEnd:    int(body.EndByte()),
								scopeNode:  n,
							}
							if fact, ok := w.fact("function", name, int(left.StartPoint().Row)+1, b); ok {
								out = append(out, fact)
							}
						}
					}
				}
			}
			for child := range w.walk.named(n) {
				walk(child)
			}
		}
		walk(root)
	}
	return out
}

// findBodySpan locates the unambiguous callable body byte range within node.
func findBodySpan(w *treeWalk, node *gotreesitter.Node) (int, int, bool) {
	lang := w.lang
	span := func(first, last *gotreesitter.Node) (int, int, bool) {
		return int(first.StartByte()), int(last.EndByte()), true
	}
	// 1. The standard tree-sitter field name.
	if body := node.ChildByFieldName("body", lang); body != nil {
		return span(body, body)
	}

	// 2. Language-specific grammar shapes.
	named := slices.Collect(w.named(node))
	switch w.name {
	case "r":
		// binary_operator lhs: identifier, rhs: function_definition
		if rhs := node.ChildByFieldName("rhs", lang); rhs != nil {
			if body := rhs.ChildByFieldName("body", lang); body != nil {
				return span(body, body)
			}
		}
	case "ocaml":
		// value_definition -> let_binding -> body
		for _, c := range named {
			if c.Type(lang) == "let_binding" {
				if body := c.ChildByFieldName("body", lang); body != nil {
					return span(body, body)
				}
			}
		}
	case "elixir":
		// (call target: (identifier "def") (arguments ...) (do_block ...))
		for _, c := range named {
			if c.Type(lang) == "do_block" {
				return span(c, c)
			}
		}
	case "clojure", "commonlisp":
		// (defn name [args] body...) and (defun (defun_header ...) body...)
		header := map[string]string{"clojure": "vec_lit", "commonlisp": "defun_header"}[w.name]
		at := slices.IndexFunc(named, func(c *gotreesitter.Node) bool { return c.Type(lang) == header })
		if at >= 0 && at+1 < len(named) {
			return span(named[at+1], named[len(named)-1])
		}
	case "scheme":
		// (define (name args...) body...)
		if len(named) >= 3 && named[1].Type(lang) == "list" {
			return span(named[2], named[len(named)-1])
		}
	case "jsonnet":
		// (bind (id) (params) <body_expr>) and (field (fieldname) (params) <body_expr>)
		params := false
		for _, child := range named {
			// Comments and what recovery skipped are extra.
			if params && !child.IsExtra() {
				return span(child, child)
			}
			params = params || child.Type(lang) == "params"
		}
	case "julia":
		// Short-form assignment definitions bind the body as the final child.
		if node.Type(lang) == "assignment" && len(named) >= 2 {
			return span(named[len(named)-1], named[len(named)-1])
		}
	}

	// 3. Unambiguous single body child by well-known node kind.
	var matched *gotreesitter.Node
	for _, c := range named {
		switch c.Type(lang) {
		case "block", "compound_statement", "statement_block", "function_body", "method_body",
			"body", "body_statement", "script_block", "closure", "do_block", "arrow_expression_clause":
			if matched != nil {
				// Ambiguous multiple body candidates — suppress.
				return 0, 0, false
			}
			matched = c
		}
	}
	if matched != nil {
		return span(matched, matched)
	}
	return 0, 0, false
}

func (w callableWalk) hashExcluding(declNode *gotreesitter.Node, prefixNodes []*gotreesitter.Node, exclStart, exclEnd int) string {
	lang, src := w.walk.lang, w.walk.src
	h := sha256.New()
	count := 0
	writeLeaf := func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		kind := n.Type(lang)
		if strings.Contains(kind, "comment") {
			return
		}
		sb := int(n.StartByte())
		eb := int(n.EndByte())
		if sb >= exclStart && eb <= exclEnd {
			return
		}
		if eb > len(src) || sb < 0 || eb < sb {
			return
		}
		_, _ = h.Write([]byte(kind))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(src[sb:eb])
		_, _ = h.Write([]byte{0})
		count++
	}
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if strings.Contains(n.Type(lang), "comment") {
			return
		}
		sb := int(n.StartByte())
		eb := int(n.EndByte())
		if sb >= exclStart && eb <= exclEnd {
			return
		}
		if n.ChildCount() == 0 {
			writeLeaf(n)
			return
		}
		for child := range w.walk.children(n) {
			walk(child)
		}
	}
	for _, pre := range prefixNodes {
		walk(pre)
	}
	walk(declNode)
	if count == 0 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (w callableWalk) hashWithin(declNode *gotreesitter.Node, inclStart, inclEnd int) string {
	lang, src := w.walk.lang, w.walk.src
	h := sha256.New()
	count := 0
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if strings.Contains(n.Type(lang), "comment") {
			return
		}
		sb := int(n.StartByte())
		eb := int(n.EndByte())
		if eb <= inclStart || sb >= inclEnd {
			return
		}
		if n.ChildCount() == 0 {
			if sb >= inclStart && eb <= inclEnd && eb <= len(src) && sb >= 0 && eb >= sb {
				_, _ = h.Write([]byte(n.Type(lang)))
				_, _ = h.Write([]byte{0})
				_, _ = h.Write(src[sb:eb])
				_, _ = h.Write([]byte{0})
				count++
			}
			return
		}
		for child := range w.walk.children(n) {
			walk(child)
		}
	}
	walk(declNode)
	if count == 0 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (w callableWalk) enclosingScope(node *gotreesitter.Node) string {
	var parts []string
	for curr := node.Parent(); curr != nil; curr = curr.Parent() {
		if !scopeContainerKinds[curr.Type(w.walk.lang)] {
			continue
		}
		name, known := w.scopes[curr]
		if !known {
			name = w.containerName(curr)
			w.scopes[curr] = name
		}
		if name != "" {
			parts = append(parts, name)
		}
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ".")
}

func (w callableWalk) containerName(node *gotreesitter.Node) string {
	lang, src := w.walk.lang, w.walk.src
	for _, field := range []string{"name", "type"} {
		if c := node.ChildByFieldName(field, lang); c != nil {
			if name := strings.TrimSpace(c.Text(src)); name != "" && !strings.ContainsAny(name, "\r\n") {
				return name
			}
		}
	}
	for c := range w.walk.named(node) {
		switch c.Type(lang) {
		case "identifier", "type_identifier", "simple_identifier", "constant", "namespace_identifier", "className", "moduleName":
			if name := strings.TrimSpace(c.Text(src)); name != "" && !strings.ContainsAny(name, "\r\n") {
				return name
			}
		}
	}
	return ""
}
