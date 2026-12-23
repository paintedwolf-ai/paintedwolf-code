package repomap

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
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
func extractCallableFacts(
	langName string,
	lang *gotreesitter.Language,
	tree *gotreesitter.Tree,
	src []byte,
	defs []DefinitionSpan,
) []CallableFact {
	if !filekind.IsCallableLanguage(langName) || tree == nil || lang == nil || tree.RootNode() == nil {
		return nil
	}
	root := tree.RootNode()
	var out []CallableFact
	type spanKey struct {
		start int
		end   int
	}
	seen := make(map[spanKey]struct{})

	for _, def := range defs {
		if !callableDefinitionKinds[def.Kind] || strings.TrimSpace(def.Name) == "" {
			continue
		}
		startU32, okStart := intToUint32(def.StartByte)
		endU32, okEnd := intToUint32(def.EndByte)
		if !okStart || !okEnd || endU32 <= startU32 {
			continue
		}
		node := findNodeByByteSpan(root, startU32, endU32)
		if node == nil || node.HasError() {
			continue
		}
		b, ok := resolveCallableBoundary(langName, lang, node)
		if !ok {
			continue
		}
		fact, ok := buildCallableFact(lang, src, def.Kind, def.Name, def.NameLine, b)
		if !ok {
			continue
		}
		seen[spanKey{start: fact.StartByte, end: fact.EndByte}] = struct{}{}
		out = append(out, fact)
	}

	// Capture named expression-body callables (e.g. JS/TS/TSX named arrows and
	// Python named lambdas) without changing published outline identities.
	for _, fact := range extractNamedExprCallables(langName, lang, root, src) {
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

func buildCallableFact(
	lang *gotreesitter.Language,
	src []byte,
	kind, name string,
	nameLine int,
	b callableBoundary,
) (CallableFact, bool) {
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

	headerHash := hashTokensExcludingRange(lang, src, b.headerRoot, b.prefixNodes, b.bodyStart, b.bodyEnd)
	bodyTarget := b.headerRoot
	if b.bodyRoot != nil {
		bodyTarget = b.bodyRoot
	}
	bodyHash := hashTokensInRange(lang, src, bodyTarget, b.bodyStart, b.bodyEnd)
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
		Scope:      enclosingLexicalScope(lang, scopeNode, src),
		NameLine:   nameLine,
		FirstLine:  firstLine,
		LastLine:   lastLine,
		StartByte:  startByte,
		EndByte:    endByte,
		HeaderHash: headerHash,
		BodyHash:   bodyHash,
	}, true
}

func findNodeByByteSpan(root *gotreesitter.Node, startByte, endByte uint32) *gotreesitter.Node {
	if root == nil || endByte <= startByte {
		return nil
	}
	curr := root.NamedDescendantForByteRange(startByte, endByte)
	for curr != nil {
		if curr.StartByte() == startByte && curr.EndByte() == endByte {
			return curr
		}
		curr = curr.Parent()
	}
	return nil
}

// resolveCallableBoundary finds the exact declaration node (including wrapping
// semantic decorators), any preceding semantic attribute siblings, and the
// unambiguous byte range [bodyStart, bodyEnd) of its callable body.
func resolveCallableBoundary(
	langName string,
	lang *gotreesitter.Language,
	node *gotreesitter.Node,
) (callableBoundary, bool) {
	declNode := node
	var prefixNodes []*gotreesitter.Node

	// Wrap enclosing C++ template declarations so template parameter lists and
	// requires-clauses are part of the callable header identity.
	for p := declNode.Parent(); p != nil && p.Type(lang) == "template_declaration"; p = declNode.Parent() {
		declNode = p
	}

	// Wrap Python / TypeScript / JavaScript decorated definitions so semantic
	// decorators are part of the header identity.
	if parent := declNode.Parent(); parent != nil {
		switch parent.Type(lang) {
		case "decorated_definition":
			declNode = parent
		case "export_statement":
			prefixNodes = append(prefixNodes, collectLeadingDecorators(lang, parent, declNode)...)
		}
	}
	// Collect contiguous preceding sibling decorators on JS/TS/TSX class methods.
	if langName == "typescript" || langName == "tsx" || langName == "javascript" {
		prefixNodes = append(prefixNodes, collectPrecedingSiblingsOfKinds(lang, declNode, "decorator")...)
	}
	// Collect contiguous preceding Rust attribute_item siblings.
	if langName == "rust" {
		prefixNodes = append(prefixNodes, collectPrecedingSiblingsOfKinds(lang, declNode, "attribute_item")...)
	}

	// Dart: function_signature / getter_signature / constructor_signature (or
	// its wrapping method_signature inside a class_body) is paired with its
	// immediately following sibling function_body.
	if langName == "dart" {
		nt := node.Type(lang)
		if nt == "function_signature" || nt == "getter_signature" || nt == "constructor_signature" {
			sigNode := node
			if p := node.Parent(); p != nil && p.Type(lang) == "method_signature" {
				sigNode = p
			}
			body := nextNamedSiblingOfKind(lang, sigNode, "function_body")
			if body == nil || body.HasError() {
				return callableBoundary{}, false
			}
			prefixNodes = append(prefixNodes, collectPrecedingSiblingsOfKinds(lang, sigNode, "annotation", "metadata")...)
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

	bodyStart, bodyEnd, ok := findBodySpan(langName, lang, node)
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

func collectLeadingDecorators(lang *gotreesitter.Language, parent, decl *gotreesitter.Node) []*gotreesitter.Node {
	var out []*gotreesitter.Node
	for i := 0; i < int(parent.NamedChildCount()); i++ {
		c := parent.NamedChild(i)
		if c == decl {
			break
		}
		if c.Type(lang) == "decorator" {
			out = append(out, c)
		}
	}
	return out
}

func collectPrecedingSiblingsOfKinds(lang *gotreesitter.Language, decl *gotreesitter.Node, kinds ...string) []*gotreesitter.Node {
	parent := decl.Parent()
	if parent == nil {
		return nil
	}
	idx := -1
	for i := 0; i < int(parent.NamedChildCount()); i++ {
		if parent.NamedChild(i) == decl {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return nil
	}
	want := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		want[k] = true
	}
	var rev []*gotreesitter.Node
	for i := idx - 1; i >= 0; i-- {
		sib := parent.NamedChild(i)
		if want[sib.Type(lang)] {
			rev = append(rev, sib)
		} else {
			break
		}
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// extractNamedExprCallables captures named expression-bodied callables such as
// JS/TS/TSX variable- or field-bound arrow functions and Python named lambdas.
func extractNamedExprCallables(
	langName string,
	lang *gotreesitter.Language,
	root *gotreesitter.Node,
	src []byte,
) []CallableFact {
	var out []CallableFact
	switch langName {
	case "javascript", "typescript", "tsx":
		var walk func(n *gotreesitter.Node)
		walk = func(n *gotreesitter.Node) {
			if n == nil || !n.IsNamed() || n.HasError() && n.IsError() {
				return
			}
			nt := n.Type(lang)
			if nt == "variable_declarator" || nt == "public_field_definition" || nt == "field_definition" {
				nameNode := n.ChildByFieldName("name", lang)
				if nameNode == nil {
					nameNode = n.ChildByFieldName("property", lang) // JavaScript's name for a field's name
				}
				valNode := n.ChildByFieldName("value", lang)
				if nameNode != nil && valNode != nil {
					vt := valNode.Type(lang)
					if vt == "arrow_function" || vt == "function_expression" {
						if body := valNode.ChildByFieldName("body", lang); body != nil {
							name := strings.TrimSpace(nameNode.Text(src))
							if name != "" {
								headerRoot := n
								if nt == "variable_declarator" {
									if p := n.Parent(); p != nil && (p.Type(lang) == "lexical_declaration" || p.Type(lang) == "variable_declaration") && p.NamedChildCount() == 1 {
										headerRoot = p
									}
								}
								kind := "function"
								var prefixNodes []*gotreesitter.Node
								if nt != "variable_declarator" {
									kind = "method"
									prefixNodes = collectPrecedingSiblingsOfKinds(lang, headerRoot, "decorator")
								}
								b := callableBoundary{
									headerRoot:  headerRoot,
									prefixNodes: prefixNodes,
									bodyStart:   int(body.StartByte()),
									bodyEnd:     int(body.EndByte()),
									scopeNode:   headerRoot,
								}
								if fact, ok := buildCallableFact(lang, src, kind, name, int(nameNode.StartPoint().Row)+1, b); ok {
									out = append(out, fact)
								}
							}
						}
					}
				}
			}
			for i := 0; i < int(n.NamedChildCount()); i++ {
				walk(n.NamedChild(i))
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
							if fact, ok := buildCallableFact(lang, src, "function", name, int(left.StartPoint().Row)+1, b); ok {
								out = append(out, fact)
							}
						}
					}
				}
			}
			for i := 0; i < int(n.NamedChildCount()); i++ {
				walk(n.NamedChild(i))
			}
		}
		walk(root)
	}
	return out
}

func nextNamedSiblingOfKind(lang *gotreesitter.Language, node *gotreesitter.Node, want string) *gotreesitter.Node {
	parent := node.Parent()
	if parent == nil {
		return nil
	}
	for i := 0; i < int(parent.NamedChildCount())-1; i++ {
		if parent.NamedChild(i) == node {
			next := parent.NamedChild(i + 1)
			if next != nil && next.Type(lang) == want {
				return next
			}
			return nil
		}
	}
	return nil
}

// findBodySpan locates the unambiguous callable body byte range within node.
func findBodySpan(langName string, lang *gotreesitter.Language, node *gotreesitter.Node) (int, int, bool) {
	// 1. Standard tree-sitter field names.
	for _, field := range []string{"body", "consequence"} {
		if body := node.ChildByFieldName(field, lang); body != nil {
			return int(body.StartByte()), int(body.EndByte()), true
		}
	}

	// 2. Language-specific grammar shapes.
	switch langName {
	case "r":
		// binary_operator lhs: identifier, rhs: function_definition
		if rhs := node.ChildByFieldName("rhs", lang); rhs != nil {
			if body := rhs.ChildByFieldName("body", lang); body != nil {
				return int(body.StartByte()), int(body.EndByte()), true
			}
		}
	case "ocaml":
		// value_definition -> let_binding -> body
		for i := 0; i < int(node.NamedChildCount()); i++ {
			c := node.NamedChild(i)
			if c.Type(lang) == "let_binding" {
				if body := c.ChildByFieldName("body", lang); body != nil {
					return int(body.StartByte()), int(body.EndByte()), true
				}
			}
		}
	case "elixir":
		// (call target: (identifier "def") (arguments ...) (do_block ...))
		for i := 0; i < int(node.NamedChildCount()); i++ {
			c := node.NamedChild(i)
			if c.Type(lang) == "do_block" {
				return int(c.StartByte()), int(c.EndByte()), true
			}
		}
	case "clojure":
		// (defn name [args] body...)
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if node.NamedChild(i).Type(lang) == "vec_lit" && i+1 < int(node.NamedChildCount()) {
				first := node.NamedChild(i + 1)
				last := node.NamedChild(int(node.NamedChildCount()) - 1)
				return int(first.StartByte()), int(last.EndByte()), true
			}
		}
	case "commonlisp":
		// (defun (defun_header ...) body...)
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if node.NamedChild(i).Type(lang) == "defun_header" && i+1 < int(node.NamedChildCount()) {
				first := node.NamedChild(i + 1)
				last := node.NamedChild(int(node.NamedChildCount()) - 1)
				return int(first.StartByte()), int(last.EndByte()), true
			}
		}
	case "scheme":
		// (define (name args...) body...)
		if node.NamedChildCount() >= 3 && node.NamedChild(1).Type(lang) == "list" {
			first := node.NamedChild(2)
			last := node.NamedChild(int(node.NamedChildCount()) - 1)
			return int(first.StartByte()), int(last.EndByte()), true
		}
	case "jsonnet":
		// (bind (id) (params) <body_expr>)
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if node.NamedChild(i).Type(lang) == "params" && i+1 < int(node.NamedChildCount()) {
				body := node.NamedChild(i + 1)
				return int(body.StartByte()), int(body.EndByte()), true
			}
		}
	case "julia":
		// Short-form assignment definitions bind the body as the final child.
		if node.Type(lang) == "assignment" && node.NamedChildCount() >= 2 {
			body := node.NamedChild(int(node.NamedChildCount()) - 1)
			return int(body.StartByte()), int(body.EndByte()), true
		}
	}

	// 3. Unambiguous single body child by well-known node kind.
	var matched *gotreesitter.Node
	for i := 0; i < int(node.NamedChildCount()); i++ {
		c := node.NamedChild(i)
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
		return int(matched.StartByte()), int(matched.EndByte()), true
	}
	return 0, 0, false
}

func hashTokensExcludingRange(
	lang *gotreesitter.Language,
	src []byte,
	declNode *gotreesitter.Node,
	prefixNodes []*gotreesitter.Node,
	exclStart, exclEnd int,
) string {
	h := sha256.New()
	count := 0
	writeLeaf := func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if isCommentNode(lang, n, src) {
			return
		}
		kind := n.Type(lang)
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
		if isCommentNode(lang, n, src) {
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
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i))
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

func hashTokensInRange(lang *gotreesitter.Language, src []byte, declNode *gotreesitter.Node, inclStart, inclEnd int) string {
	h := sha256.New()
	count := 0
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if isCommentNode(lang, n, src) {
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
		for i := 0; i < int(n.ChildCount()); i++ {
			walk(n.Child(i))
		}
	}
	walk(declNode)
	if count == 0 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func enclosingLexicalScope(lang *gotreesitter.Language, node *gotreesitter.Node, src []byte) string {
	var parts []string
	if name := writtenScope(lang, node, src); name != "" {
		parts = append(parts, name)
	}
	for curr := node.Parent(); curr != nil; curr = curr.Parent() {
		kind := curr.Type(lang)
		if !scopeContainerKinds[kind] && kind != "call" {
			continue
		}
		if name := containerNodeName(lang, curr, src); name != "" {
			parts = append(parts, name)
		}
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ".")
}

// writtenScope is the scope a declaration names itself, where its enclosing
// syntax does not: a Go receiver, C++ A::Run, Lua A.Run and A:Run.
func writtenScope(lang *gotreesitter.Language, node *gotreesitter.Node, src []byte) string {
	if receiver := node.ChildByFieldName("receiver", lang); receiver != nil {
		return firstNodeText(lang, receiver, src, "type_identifier")
	}
	for node.Type(lang) == "template_declaration" && node.NamedChildCount() > 0 {
		node = node.NamedChild(int(node.NamedChildCount()) - 1)
	}
	name := node.ChildByFieldName("name", lang)
	if name == nil {
		name = node.ChildByFieldName("declarator", lang)
	}
	name = qualifiedName(lang, name)
	if name == nil {
		return ""
	}
	last := name
	for last != nil && last.Type(lang) == name.Type(lang) && last.NamedChildCount() > 0 {
		last = last.NamedChild(int(last.NamedChildCount()) - 1)
	}
	qualifier := string(src[name.StartByte():last.StartByte()])
	return strings.ReplaceAll(strings.TrimRight(qualifier, ":. \t\r\n"), "::", ".")
}

// qualifiedName finds the qualified name in a declarator, which may wrap it for
// pointers, references and parameters.
func qualifiedName(lang *gotreesitter.Language, node *gotreesitter.Node) *gotreesitter.Node {
	if node == nil {
		return nil
	}
	switch node.Type(lang) {
	case "qualified_identifier", "dot_index_expression", "method_index_expression":
		return node
	case "function_declarator":
		return qualifiedName(lang, node.ChildByFieldName("declarator", lang))
	case "pointer_declarator", "reference_declarator":
		if node.NamedChildCount() > 0 {
			return qualifiedName(lang, node.NamedChild(int(node.NamedChildCount())-1))
		}
	}
	return nil
}

func firstNodeText(lang *gotreesitter.Language, node *gotreesitter.Node, src []byte, kind string) string {
	if node.Type(lang) == kind {
		return strings.TrimSpace(node.Text(src))
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		if name := firstNodeText(lang, node.NamedChild(i), src, kind); name != "" {
			return name
		}
	}
	return ""
}

func containerNodeName(lang *gotreesitter.Language, node *gotreesitter.Node, src []byte) string {
	if node.Type(lang) == "call" {
		return elixirModuleName(lang, node, src)
	}
	for _, field := range []string{"name", "type"} {
		if c := node.ChildByFieldName(field, lang); c != nil {
			if name := strings.TrimSpace(c.Text(src)); name != "" && !strings.ContainsAny(name, "\r\n") {
				return name
			}
		}
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		c := node.NamedChild(i)
		switch c.Type(lang) {
		case "identifier", "type_identifier", "simple_identifier", "constant", "namespace_identifier", "className", "moduleName":
			if name := strings.TrimSpace(c.Text(src)); name != "" && !strings.ContainsAny(name, "\r\n") {
				return name
			}
		}
	}
	return ""
}

// elixirModuleName names the module that a call defines. Elixir has no syntax of
// its own for modules, and any other call is no scope.
func elixirModuleName(lang *gotreesitter.Language, call *gotreesitter.Node, src []byte) string {
	target := call.ChildByFieldName("target", lang)
	if target == nil {
		return ""
	}
	switch target.Text(src) {
	case "defmodule", "defprotocol", "defimpl":
		return firstNodeText(lang, call, src, "alias")
	}
	return ""
}
