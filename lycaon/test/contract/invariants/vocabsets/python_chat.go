package vocabsets

import (
	"slices"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// Concrete reply objects and chunks are observations. Constrain the
// enclosing producer and the actual use of the object. Never infer a
// record from serialization, matching keys or a method name alone.
func (s pySource) chatReply(n *gotreesitter.Node, keys []string, rel string) bool {
	if s.kind(n) != "dictionary" {
		return false
	}
	fn := n.Parent()
	for fn != nil && s.kind(fn) != "function_definition" {
		fn = fn.Parent()
	}
	name := s.text(s.field(fn, "name"))
	switch {
	case strings.HasPrefix(rel, "scripts/linux_release/installed_cases/"):
		if name != "completion" && name != "stream_choices" {
			return false
		}
	case rel == "scripts/coordinator-benchmark/grounding/suites/gb09_exploration/synthetic.py":
		if name != "__call__" {
			return false
		}
	case rel == "scripts/coordinator-benchmark/wea/tb09_sidecar_runner.py":
		if name != "_handle" {
			return false
		}
	case rel == "scripts/bialy/custom_model/data.py":
		if name != "assistant" {
			return false
		}
	case rel == "scripts/bialy/custom_model/receipts.py":
		if name != "openai_chat" {
			return false
		}
	default:
		return false
	}
	parent := n.Parent()
	field := func(pair *gotreesitter.Node, key string) bool {
		return s.kind(pair) == "pair" && s.literal(s.field(pair, "key")) == key
	}
	switch {
	case slices.Equal(keys, []string{"choices", "created", "id", "model", "object", "usage"}):
		return s.responseBody(n)
	case slices.Equal(keys, []string{"completion_tokens", "prompt_tokens", "total_tokens"}):
		if !field(parent, "usage") || !s.responseBody(parent.Parent()) {
			return false
		}
		for _, key := range keys {
			if s.kind(s.dictValue(n, key)) != "integer" {
				return false
			}
		}
		return true
	case slices.Equal(keys, []string{"delta", "finish_reason", "index"}), slices.Equal(keys, []string{"finish_reason", "index", "message"}):
		if s.kind(s.dictValue(n, "index")) != "integer" {
			return false
		}
		if s.kind(parent) == "yield" {
			return name == "stream_choices" && s.dictValue(n, "delta") != nil
		}
		return s.kind(parent) == "list" && field(parent.Parent(), "choices") && s.responseBody(parent.Parent().Parent())
	case slices.Equal(keys, []string{"content", "role", "tool_calls"}):
		return s.literal(s.dictValue(n, "role")) == "assistant" && name == "assistant" && s.kind(parent) == "return_statement" && s.kind(s.dictValue(n, "tool_calls")) == "list_comprehension"
	case slices.Equal(keys, []string{"function", "id", "type"}):
		f := s.dictValue(n, "function")
		if s.literal(s.dictValue(n, "type")) != "function" || s.dictValue(f, "name") == nil || s.dictValue(f, "arguments") == nil || s.kind(parent) != "list_comprehension" {
			return false
		}
		use := parent.Parent()
		if field(use, "tool_calls") {
			return s.kind(use.Parent().Parent()) == "return_statement" && s.literal(s.dictValue(use.Parent(), "role")) == "assistant"
		}
		left := s.field(use, "left")
		return s.kind(use) == "assignment" && s.kind(left) == "subscript" && s.literal(s.field(left, "subscript")) == "tool_calls"
	}
	return false
}

// A locally bound response must flow exclusively to the encoder. An
// additional membership check, rebind or other read invalidates the proof.
func (s pySource) responseBody(n *gotreesitter.Node) bool {
	tag := s.literal(s.dictValue(n, "object"))
	if tag != "chat.completion" && tag != "chat.completion.chunk" || s.kind(s.dictValue(n, "choices")) != "list" || s.dictValue(n, "model") == nil || s.dictValue(n, "id") == nil {
		return false
	}
	use := n.Parent()
	if s.kind(use) == "return_statement" {
		return true
	}
	if s.kind(use) != "assignment" || s.kind(s.field(use, "left")) != "identifier" {
		return false
	}
	name := s.text(s.field(use, "left"))
	fn := use.Parent()
	for fn != nil && s.kind(fn) != "function_definition" {
		fn = fn.Parent()
	}
	reads, unsafe := 0, false
	var visit func(*gotreesitter.Node)
	visit = func(node *gotreesitter.Node) {
		if node == nil || unsafe {
			return
		}
		if node.StartByte() > n.EndByte() && s.kind(node) == "identifier" && s.text(node) == name {
			args := node.Parent()
			if s.kind(args) != "argument_list" || args.NamedChildCount() != 1 || s.text(s.field(args.Parent(), "function")) != "json.dumps" {
				unsafe = true
				return
			}
			reads++
		}
		for i := 0; i < node.NamedChildCount(); i++ {
			visit(node.NamedChild(i))
		}
	}
	visit(fn)
	return !unsafe && reads == 1
}
