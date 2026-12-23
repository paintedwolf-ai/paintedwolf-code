package vocabsets

import (
	"slices"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

type pySource struct {
	l   *gotreesitter.Language
	src []byte
}

func (s pySource) field(n *gotreesitter.Node, key string) *gotreesitter.Node {
	if n == nil {
		return nil
	}
	return n.ChildByFieldName(key, s.l)
}

func (s pySource) text(n *gotreesitter.Node) string {
	if n == nil {
		return ""
	}
	return n.Text(s.src)
}

func (s pySource) kind(n *gotreesitter.Node) string {
	if n == nil {
		return ""
	}
	return n.Type(s.l)
}

func (s pySource) literal(n *gotreesitter.Node) string {
	if n == nil {
		return ""
	}
	value, _ := pyStringLiteral(n, s.l, s.src)
	return value
}

// dictValue reads a named field, leaving splats and computed keys unresolved.
func (s pySource) dictValue(n *gotreesitter.Node, name string) *gotreesitter.Node {
	if s.kind(n) != "dictionary" {
		return nil
	}
	var value *gotreesitter.Node
	for i := 0; i < n.NamedChildCount(); i++ {
		pair := n.NamedChild(i)
		if s.kind(pair) == "comment" {
			continue
		}
		key := s.literal(s.field(pair, "key"))
		if key == "" {
			return nil
		}
		if key == name {
			if value != nil {
				return nil
			}
			value = s.field(pair, "value")
		}
	}
	return value
}

// A request's method and URL alone cannot separate a transport from a
// validator. Only accept an immediate body at the specific harness endpoint.
func (s pySource) harnessResponse(n *gotreesitter.Node) bool {
	args := n.Parent()
	if s.kind(args) != "argument_list" || args.NamedChildCount() < 2 || args.NamedChild(1).StartByte() != n.StartByte() || s.literal(args.NamedChild(0)) != "/harness/llm/respond" {
		return false
	}
	switch s.text(s.field(args.Parent(), "function")) {
	case "app.request", "application.request", "self._transport.request", "self.app.request", "self.request":
		keys, ok := pyDictStringKeyMembers(n, s.l, s.src)
		if !ok || (!slices.Equal(keys, []string{"id", "tool_calls"}) && !slices.Equal(keys, []string{"content", "id", "tool_calls"})) {
			return false
		}
		return s.dictValue(n, "id") != nil && s.dictValue(n, "tool_calls") != nil
	}
	return false
}

// The harness consumes a list of call records. The arguments inside a
// record are deliberately not covered: they can contain a dispatch table.
func (s pySource) toolCall(n *gotreesitter.Node, rel string) bool {
	list := n.Parent()
	if s.kind(list) != "list" && s.kind(list) != "tuple" {
		return false
	}
	if s.literal(s.dictValue(n, "name")) == "" || s.kind(s.dictValue(n, "args")) != "dictionary" {
		return false
	}
	id := s.dictValue(n, "id")
	if s.literal(id) == "" && (s.kind(id) != "call" || s.text(s.field(id, "function")) != "str") {
		return false
	}
	parent := list.Parent()
	switch s.kind(parent) {
	case "pair":
		return s.literal(s.field(parent, "key")) == "tool_calls" && s.harnessResponse(parent.Parent())
	case "keyword_argument":
		if s.text(s.field(parent, "name")) != "tool_calls" || s.kind(parent.Parent()) != "argument_list" {
			return false
		}
		args := parent.Parent()
		if !strings.HasPrefix(rel, "scripts/coordinator-benchmark/grounding/") || args.NamedChildCount() < 2 {
			return false
		}
		switch s.text(s.field(args.Parent(), "function")) {
		case "client.respond", "ctx.client.respond", "self.client.respond":
			request := args.NamedChild(0)
			return s.kind(request) == "subscript" && s.literal(s.field(request, "subscript")) == "id"
		}
	}
	return false
}

// A line-numbered evidence record nested in a verdict carries concrete
// coordinates. A list of required fields or a dictionary of handlers has
// neither that nesting nor those scalar values.
func (s pySource) citedEvidence(n *gotreesitter.Node, keys []string) bool {
	if !slices.Equal(keys, []string{"handle", "line", "path"}) && !slices.Equal(keys, []string{"excerpt", "handle", "line", "path"}) {
		return false
	}
	list := n.Parent()
	if s.kind(list) != "list" || s.kind(list.Parent()) != "pair" || s.literal(s.field(list.Parent(), "key")) != "cited_evidence" {
		return false
	}
	verdict := s.dictValue(list.Parent().Parent(), "verdict")
	if s.literal(s.dictValue(verdict, "verdict")) == "" || s.kind(s.dictValue(n, "line")) != "integer" {
		return false
	}
	for _, key := range keys {
		if key != "line" && s.literal(s.dictValue(n, key)) == "" {
			return false
		}
	}
	return true
}

func pyRecordUse(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, keys []string, rel string) string {
	s := pySource{lang, src}
	if slices.Equal(keys, []string{"args", "id", "name"}) && s.toolCall(n, rel) {
		return "harness response tool call"
	}
	if slices.Equal(keys, []string{"stderr", "stdout"}) && s.childBuffers(n) {
		return "subprocess output buffers"
	}
	if s.checkDetail(n, keys, rel) {
		return "recorded assertion detail"
	}
	if s.citedEvidence(n, keys) {
		return "line-numbered verdict evidence"
	}
	if s.harnessResponse(n) {
		return "direct harness response"
	}
	if s.chatReply(n, keys, rel) {
		return "concrete chat fixture response"
	}
	// Serialization alone proves neither a transport nor a record shape.
	return ""
}

// Record both lexical scope and use, so a set in another branch or a new
// validator in the same module cannot inherit a record's disposition.
func pyUse(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	s := pySource{lang, src}
	parts := []string{s.kind(n)}
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch k := s.kind(p); k {
		case "function_definition", "class_definition", "keyword_argument":
			parts = append(parts, s.text(s.field(p, "name")))
		case "call":
			fn := s.field(p, "function")
			if s.kind(fn) == "attribute" {
				// The receiver's literal shape and members are already part of
				// the identity. Its formatting and data values are not bindings.
				object := s.field(fn, "object")
				if object != nil && object.StartByte() == n.StartByte() && object.EndByte() == n.EndByte() {
					parts = append(parts, "literal."+s.text(s.field(fn, "attribute"))+"()")
					continue
				}
			}
			parts = append(parts, s.text(fn)+"()")
		case "assignment":
			parts = append(parts, "="+s.text(s.field(p, "left")))
		case "pair":
			parts = append(parts, s.literal(s.field(p, "key")))
		case "comparison_operator", "return_statement", "for_statement", "subscript", "list", "tuple", "set", "dictionary":
			parts = append(parts, k)
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, "/")
}
