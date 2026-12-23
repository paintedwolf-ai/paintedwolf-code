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

// callableReader reads the callables of one parsed file as its grammar declares
// them.
type callableReader struct {
	facts    *filekind.CallableGrammar
	lang     *gotreesitter.Language
	src      []byte
	comments []string
	sections map[*gotreesitter.Node][]openSection
}

// openSection is a scope without a body of its own: it covers what follows it.
type openSection struct {
	start uint32
	name  string
}

type callableBoundary struct {
	headerRoot  *gotreesitter.Node
	prefixNodes []*gotreesitter.Node
	body        nodeRun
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
	facts := filekind.CallableFacts(langName)
	if facts == nil || tree == nil || lang == nil || tree.RootNode() == nil {
		return nil
	}
	root := tree.RootNode()
	r := &callableReader{facts: facts, lang: lang, src: src, comments: filekind.CommentKinds(langName)}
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
		b, ok := r.boundary(node)
		if !ok {
			continue
		}
		fact, ok := r.fact(def.Kind, def.Name, def.NameLine, b)
		if !ok {
			continue
		}
		seen[spanKey{start: fact.StartByte, end: fact.EndByte}] = struct{}{}
		out = append(out, fact)
	}

	for _, fact := range r.boundCallables(root) {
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

func (r *callableReader) fact(kind, name string, nameLine int, b callableBoundary) (CallableFact, bool) {
	bodyStart, bodyEnd := int(b.body.first.StartByte()), int(b.body.last.EndByte())
	if b.headerRoot.HasError() || b.body.first.HasError() || b.body.last.HasError() || bodyEnd <= bodyStart {
		return CallableFact{}, false
	}
	headerHash := r.hashTokens(append(b.prefixNodes, b.headerRoot), func(start, end int) bool {
		return start < bodyStart || end > bodyEnd
	})
	bodyHash := r.hashTokens(siblingsThrough(b.body), func(int, int) bool { return true })
	if headerHash == "" || bodyHash == "" {
		return CallableFact{}, false
	}

	first := b.headerRoot
	if len(b.prefixNodes) > 0 {
		first = b.prefixNodes[0]
	}
	last := b.headerRoot
	if b.body.last.EndByte() > last.EndByte() {
		last = b.body.last
	}
	startByte, endByte := int(first.StartByte()), int(last.EndByte())
	endPt := last.EndPoint()
	firstLine, lastLine := InclusiveLineSpan(startByte, endByte, int(first.StartPoint().Row), int(endPt.Row), int(endPt.Column))
	return CallableFact{
		Kind:       kind,
		Name:       name,
		Scope:      r.enclosingScope(b.scopeNode),
		NameLine:   nameLine,
		FirstLine:  firstLine,
		LastLine:   lastLine,
		StartByte:  startByte,
		EndByte:    endByte,
		HeaderHash: headerHash,
		BodyHash:   bodyHash,
	}, true
}

func siblingsThrough(run nodeRun) []*gotreesitter.Node {
	out := []*gotreesitter.Node{run.first}
	for node := run.first; node != run.last; {
		node = node.NextSibling()
		if node == nil {
			break
		}
		out = append(out, node)
	}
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

// boundary finds the parts of the declaration at node: its header with what
// completes or precedes it, and its body.
func (r *callableReader) boundary(node *gotreesitter.Node) (callableBoundary, bool) {
	decl := node
	for p := decl.Parent(); p != nil && slices.Contains(r.facts.Wraps, p.Type(r.lang)); p = decl.Parent() {
		decl = p
	}
	body, ok := r.bodyOf(node)
	if !ok {
		body, ok = r.bodyOf(decl)
	}
	return callableBoundary{
		headerRoot:  decl,
		prefixNodes: r.prefixesOf(decl),
		body:        body,
		scopeNode:   node,
	}, ok
}

func (r *callableReader) bodyOf(node *gotreesitter.Node) (nodeRun, bool) {
	for _, path := range r.facts.Body {
		if body, ok := locate(r.lang, node, path); ok {
			return body, true
		}
	}
	return nodeRun{}, false
}

// prefixesOf returns the declared prefixes that stand directly before decl.
func (r *callableReader) prefixesOf(decl *gotreesitter.Node) []*gotreesitter.Node {
	if len(r.facts.Prefixes) == 0 {
		return nil
	}
	var out []*gotreesitter.Node
	for near := decl.PrevSibling(); near != nil; near = near.PrevSibling() {
		if !near.IsNamed() {
			continue
		}
		if !slices.Contains(r.facts.Prefixes, near.Type(r.lang)) {
			break
		}
		out = append(out, near)
	}
	slices.Reverse(out)
	return out
}

// boundCallables finds callable values that a statement names, such as an arrow
// function in a variable.
func (r *callableReader) boundCallables(root *gotreesitter.Node) []CallableFact {
	if len(r.facts.Bindings) == 0 {
		return nil
	}
	var out []CallableFact
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil || n.IsError() {
			return
		}
		if binding, ok := r.facts.Bindings[n.Type(r.lang)]; ok {
			if fact, ok := r.boundCallable(n, binding); ok {
				out = append(out, fact)
			}
		}
		for i := range int(n.NamedChildCount()) {
			walk(n.NamedChild(i))
		}
	}
	walk(root)
	return out
}

func (r *callableReader) boundCallable(n *gotreesitter.Node, binding filekind.Binding) (CallableFact, bool) {
	nameAt, named := locate(r.lang, n, binding.Name)
	valueAt, valued := locate(r.lang, n, binding.Value)
	if !named || !valued {
		return CallableFact{}, false
	}
	name, value := nameAt.first, valueAt.first
	if name.NamedChildCount() > 0 || !slices.Contains(binding.Callables, value.Type(r.lang)) {
		return CallableFact{}, false
	}
	body, ok := r.bodyOf(value)
	if !ok {
		return CallableFact{}, false
	}
	header := n
	if p := n.Parent(); p != nil && p.NamedChildCount() == 1 && slices.Contains(binding.Statement, p.Type(r.lang)) {
		header = p
	}
	return r.fact(binding.Kind, strings.TrimSpace(name.Text(r.src)), int(name.StartPoint().Row)+1, callableBoundary{
		headerRoot:  header,
		prefixNodes: r.prefixesOf(header),
		body:        body,
		scopeNode:   n,
	})
}

// hashTokens identifies the tokens of nodes that include accepts. Comments and
// layout do not count.
func (r *callableReader) hashTokens(nodes []*gotreesitter.Node, include func(start, end int) bool) string {
	h := sha256.New()
	count := 0
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		start, end := int(n.StartByte()), int(n.EndByte())
		if !include(start, end) || isCommentNode(r.comments, r.lang, n, r.src) {
			return
		}
		if n.ChildCount() > 0 {
			for i := range int(n.ChildCount()) {
				walk(n.Child(i))
			}
			return
		}
		if end > len(r.src) || end < start {
			return
		}
		_, _ = h.Write([]byte(n.Type(r.lang)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(r.src[start:end])
		_, _ = h.Write([]byte{0})
		count++
	}
	for _, node := range nodes {
		walk(node)
	}
	if count == 0 {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (r *callableReader) enclosingScope(node *gotreesitter.Node) string {
	parts := r.statedScope(node)
	for curr := node; curr != nil; curr = curr.Parent() {
		if curr != node {
			if name, ok := r.scopeName(curr); ok {
				parts = append(parts, name)
			}
		}
		if name := r.sectionBefore(curr); name != "" {
			parts = append(parts, name)
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, ".")
}

// scopeName names the scope that node opens for what it holds.
func (r *callableReader) scopeName(node *gotreesitter.Node) (string, bool) {
	paths, ok := r.facts.Scopes[node.Type(r.lang)]
	if !ok {
		return "", false
	}
	if heads := r.facts.ScopeHeads; heads.At != "" && !slices.Contains(heads.Are, textAt(r.lang, node, heads.At, r.src)) {
		return "", false
	}
	var names []string
	for _, path := range paths {
		if name := textAt(r.lang, node, path, r.src); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return node.Type(r.lang), true
	}
	return strings.Join(names, " "), true
}

// sectionBefore names the last section beside node that node stands in.
func (r *callableReader) sectionBefore(node *gotreesitter.Node) string {
	parent := node.Parent()
	if len(r.facts.Sections) == 0 || parent == nil {
		return ""
	}
	open, known := r.sections[parent]
	if !known {
		for i := range int(parent.NamedChildCount()) {
			child := parent.NamedChild(i)
			body, ok := r.facts.Sections[child.Type(r.lang)]
			if !ok || namedPart(r.lang, child, body) != nil {
				continue
			}
			if name, ok := r.scopeName(child); ok {
				open = append(open, openSection{start: child.StartByte(), name: name})
			}
		}
		if r.sections == nil {
			r.sections = make(map[*gotreesitter.Node][]openSection)
		}
		r.sections[parent] = open
	}
	after := sort.Search(len(open), func(i int) bool { return open[i].start >= node.StartByte() })
	if after == 0 {
		return ""
	}
	return open[after-1].name
}

// statedScope is the scope a declaration names itself, where the syntax around
// it does not: a Go receiver, C++ A::Run, Lua A.Run and A:Run.
func (r *callableReader) statedScope(node *gotreesitter.Node) []string {
	var parts []string
	for _, path := range r.facts.OwnScope {
		if name := textAt(r.lang, node, path, r.src); name != "" {
			parts = append(parts, name)
		}
	}
	written := r.facts.QualifiedName
	if written.At == "" {
		return parts
	}
	name, ok := locate(r.lang, node, written.At)
	if !ok || !slices.Contains(written.Are, name.first.Type(r.lang)) {
		return parts
	}
	last := name.first
	for slices.Contains(written.Are, last.Type(r.lang)) && last.NamedChildCount() > 0 {
		last = last.NamedChild(int(last.NamedChildCount()) - 1)
	}
	qualifier := strings.TrimRight(string(r.src[name.first.StartByte():last.StartByte()]), ":. \t\r\n")
	return append(parts, strings.ReplaceAll(qualifier, "::", "."))
}
