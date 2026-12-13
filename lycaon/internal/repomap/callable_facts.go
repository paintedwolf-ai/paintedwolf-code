package repomap

import (
	"crypto/sha256"
	"encoding/hex"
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

// CallableChangeKind classifies a net callable change between revisions.
type CallableChangeKind string

const (
	CallableRemoved          CallableChangeKind = "removed"
	CallableSignatureChanged CallableChangeKind = "signature_changed"
	CallableBodyChanged      CallableChangeKind = "body_changed"
	CallableCreated          CallableChangeKind = "created"
)

// CallableChange is one unambiguous net change to a callable declaration.
type CallableChange struct {
	Kind   CallableChangeKind
	Name   string // old name on removal, shared name on signature/body change, new name on creation
	Scope  string
	Decl   string // "function", "method", "constructor"
	Before *CallableFact
	After  *CallableFact
}

var callableDefinitionKinds = map[string]bool{
	"function":    true,
	"method":      true,
	"constructor": true,
}

var scopeContainerKinds = map[string]bool{
	"class_declaration":        true,
	"class_definition":         true,
	"class_specifier":          true,
	"class_statement":          true,
	"class":                    true,
	"struct_specifier":         true,
	"struct_item":              true,
	"struct_definition":        true,
	"struct_declaration":       true,
	"impl_item":                true,
	"trait_item":               true,
	"trait_definition":         true,
	"trait_declaration":        true,
	"interface_declaration":    true,
	"protocol_declaration":     true,
	"object_declaration":       true,
	"object_definition":        true,
	"module_definition":        true,
	"module":                   true,
	"namespace_definition":     true,
	"contract_declaration":     true,
	"library_declaration":      true,
	"template_definition":      true,
	"dataclass":                true,
	"function_declaration":     true,
	"function_definition":      true,
	"method_declaration":       true,
	"method_definition":        true,
	"function_item":            true,
}

// extractCallableFacts builds header and body CST fingerprints for every
// unambiguous callable declaration in tree.
func extractCallableFacts(
	langName string,
	lang *gotreesitter.Language,
	tree *gotreesitter.Tree,
	src []byte,
	defs []DefinitionSpan,
) []CallableFact {
	if !filekind.IsCallableLanguage(langName) || tree == nil || lang == nil || tree.RootNode() == nil || len(defs) == 0 {
		return nil
	}
	root := tree.RootNode()
	var out []CallableFact
	for _, def := range defs {
		if !callableDefinitionKinds[def.Kind] || strings.TrimSpace(def.Name) == "" {
			continue
		}
		node := findNodeByByteSpan(root, uint32(def.StartByte), uint32(def.EndByte))
		if node == nil || node.HasError() {
			continue
		}
		declNode, extraPrefixNodes, bodyStart, bodyEnd, ok := resolveCallableBoundary(langName, lang, node)
		if !ok || declNode == nil || declNode.HasError() {
			continue
		}
		if bodyEnd <= bodyStart || bodyStart < int(declNode.StartByte()) || bodyEnd > int(declNode.EndByte()) {
			continue
		}
		headerHash := hashTokensExcludingRange(lang, src, declNode, extraPrefixNodes, bodyStart, bodyEnd)
		bodyHash := hashTokensInRange(lang, src, declNode, bodyStart, bodyEnd)
		if headerHash == "" || bodyHash == "" {
			continue
		}
		startByte := int(declNode.StartByte())
		startRow := int(declNode.StartPoint().Row)
		for _, pre := range extraPrefixNodes {
			if int(pre.StartByte()) < startByte {
				startByte = int(pre.StartByte())
				startRow = int(pre.StartPoint().Row)
			}
		}
		endByte := int(declNode.EndByte())
		endPt := declNode.EndPoint()
		firstLine, lastLine := InclusiveLineSpan(startByte, endByte, startRow, int(endPt.Row), int(endPt.Column))

		out = append(out, CallableFact{
			Kind:       def.Kind,
			Name:       def.Name,
			Scope:      enclosingLexicalScope(lang, declNode, src),
			NameLine:   def.NameLine,
			FirstLine:  firstLine,
			LastLine:   lastLine,
			StartByte:  startByte,
			EndByte:    endByte,
			HeaderHash: headerHash,
			BodyHash:   bodyHash,
		})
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
) (declNode *gotreesitter.Node, prefixNodes []*gotreesitter.Node, bodyStart, bodyEnd int, ok bool) {
	declNode = node
	// Wrap Python / TypeScript / JavaScript decorated definitions so semantic
	// decorators are part of the header identity.
	if parent := declNode.Parent(); parent != nil {
		pt := parent.Type(lang)
		if pt == "decorated_definition" || pt == "export_statement" {
			// For export_statement, only adopt if it wraps this single declaration.
			if pt == "decorated_definition" {
				declNode = parent
			} else if pt == "export_statement" {
				prefixNodes = append(prefixNodes, collectLeadingDecorators(lang, parent, declNode)...)
			}
		}
	}
	// Collect contiguous preceding Rust attribute_item siblings.
	if langName == "rust" {
		prefixNodes = append(prefixNodes, collectPrecedingRustAttributes(lang, declNode)...)
	}

	// Dart: function_signature / getter_signature / constructor_signature is
	// immediately followed by a sibling function_body in its parent.
	if langName == "dart" {
		nt := node.Type(lang)
		if nt == "function_signature" || nt == "getter_signature" || nt == "constructor_signature" {
			if body := nextNamedSiblingOfKind(lang, node, "function_body"); body != nil {
				parent := node.Parent()
				if parent != nil {
					return parent, prefixNodes, int(body.StartByte()), int(body.EndByte()), true
				}
			}
			return nil, nil, 0, 0, false
		}
	}

	// Find the body on the underlying function/method node.
	bodyStart, bodyEnd, ok = findBodySpan(langName, lang, node)
	if !ok {
		return nil, nil, 0, 0, false
	}
	return declNode, prefixNodes, bodyStart, bodyEnd, true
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

func collectPrecedingRustAttributes(lang *gotreesitter.Language, decl *gotreesitter.Node) []*gotreesitter.Node {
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
	var rev []*gotreesitter.Node
	for i := idx - 1; i >= 0; i-- {
		sib := parent.NamedChild(i)
		if sib.Type(lang) == "attribute_item" {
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
		// assignment: f(x) = expr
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
	for curr := node.Parent(); curr != nil; curr = curr.Parent() {
		kind := curr.Type(lang)
		if !scopeContainerKinds[kind] {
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

func containerNodeName(lang *gotreesitter.Language, node *gotreesitter.Node, src []byte) string {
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

// DiffCallables compares before and after callable facts for one file revision
// pair and returns unambiguous net changes (removals, signature changes, body
// changes, and newly created declarations). Duplicate keys in the same scope
// are treated as ambiguous and suppressed.
func DiffCallables(lang string, before, after []CallableFact) []CallableChange {
	type declKey struct {
		scope string
		kind  string
		name  string
	}
	keyOf := func(f CallableFact) declKey {
		return declKey{
			scope: f.Scope,
			kind:  f.Kind,
			name:  filekind.NormalizeIdentifier(lang, f.Name),
		}
	}
	beforeMap := make(map[declKey][]CallableFact, len(before))
	for _, f := range before {
		k := keyOf(f)
		beforeMap[k] = append(beforeMap[k], f)
	}
	afterMap := make(map[declKey][]CallableFact, len(after))
	for _, f := range after {
		k := keyOf(f)
		afterMap[k] = append(afterMap[k], f)
	}

	var changes []CallableChange
	for k, bList := range beforeMap {
		if len(bList) != 1 {
			continue // ambiguous duplicate key in before
		}
		b := bList[0]
		aList, exists := afterMap[k]
		if !exists {
			bCopy := b
			changes = append(changes, CallableChange{
				Kind:   CallableRemoved,
				Name:   b.Name,
				Scope:  b.Scope,
				Decl:   b.Kind,
				Before: &bCopy,
			})
			continue
		}
		if len(aList) != 1 {
			continue // ambiguous duplicate key in after
		}
		a := aList[0]
		if b.HeaderHash != a.HeaderHash {
			bCopy, aCopy := b, a
			changes = append(changes, CallableChange{
				Kind:   CallableSignatureChanged,
				Name:   a.Name,
				Scope:  a.Scope,
				Decl:   a.Kind,
				Before: &bCopy,
				After:  &aCopy,
			})
		} else if b.BodyHash != a.BodyHash {
			bCopy, aCopy := b, a
			changes = append(changes, CallableChange{
				Kind:   CallableBodyChanged,
				Name:   a.Name,
				Scope:  a.Scope,
				Decl:   a.Kind,
				Before: &bCopy,
				After:  &aCopy,
			})
		}
	}
	for k, aList := range afterMap {
		if len(aList) != 1 {
			continue
		}
		if _, exists := beforeMap[k]; exists {
			continue
		}
		a := aList[0]
		aCopy := a
		changes = append(changes, CallableChange{
			Kind:  CallableCreated,
			Name:  a.Name,
			Scope: a.Scope,
			Decl:  a.Kind,
			After: &aCopy,
		})
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Kind != changes[j].Kind {
			return callableChangeOrder(changes[i].Kind) < callableChangeOrder(changes[j].Kind)
		}
		if changes[i].Scope != changes[j].Scope {
			return changes[i].Scope < changes[j].Scope
		}
		return changes[i].Name < changes[j].Name
	})
	return changes
}

func callableChangeOrder(k CallableChangeKind) int {
	switch k {
	case CallableRemoved:
		return 0
	case CallableSignatureChanged:
		return 1
	case CallableBodyChanged:
		return 2
	case CallableCreated:
		return 3
	default:
		return 4
	}
}
