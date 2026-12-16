package vocabsets

import (
	"slices"

	"github.com/odvcencio/gotreesitter"
)

// The WEA runner appends _check's fourth parameter as diagnostic detail.
// Do not elide its test condition, other arguments, or nested dictionaries.
func (s pySource) checkDetail(n *gotreesitter.Node, keys []string, rel string) bool {
	if rel != "scripts/coordinator-benchmark/wea/tb03_tb04_sidecar_runner.py" || n.NamedChildCount() != 2 {
		return false
	}
	arg := n
	if s.kind(n.Parent()) == "list_comprehension" && s.field(n.Parent(), "body") == n {
		arg = n.Parent()
	}
	args := arg.Parent()
	if s.kind(args) != "argument_list" || args.NamedChildCount() != 4 || args.NamedChild(3).StartByte() != arg.StartByte() || s.text(s.field(args.Parent(), "function")) != "_check" || s.text(args.NamedChild(0)) != "checks" || s.literal(args.NamedChild(1)) == "" {
		return false
	}
	if slices.Equal(keys, []string{"after", "before"}) {
		for _, key := range keys {
			entry := s.dictValue(n, key)
			if s.kind(entry) != "identifier" && s.kind(entry) != "subscript" {
				return false
			}
		}
		return true
	}
	if !slices.Equal(keys, []string{"code", "outcome"}) {
		return false
	}
	code, outcome := s.dictValue(n, "code"), s.dictValue(n, "outcome")
	if arg != n {
		return s.kind(code) == "subscript" && s.kind(outcome) == "subscript" && s.literal(s.field(code, "subscript")) == "code" && s.literal(s.field(outcome, "subscript")) == "outcome" && s.text(s.field(code, "value")) == s.text(s.field(outcome, "value"))
	}
	get := s.field(outcome, "function")
	params := s.field(outcome, "arguments")
	return s.kind(code) == "identifier" && s.kind(outcome) == "call" && s.text(s.field(get, "attribute")) == "get" && params != nil && params.NamedChildCount() == 1 && s.literal(params.NamedChild(0)) == "outcome"
}

// Empty mutable buffers for a child with two piped descriptors are storage.
// Require an actual write through the binding. A reader or validator alone,
// or a dictionary passed to another function, does not establish that use.
func (s pySource) childBuffers(n *gotreesitter.Node) bool {
	assign := n.Parent()
	if s.kind(assign) != "assignment" || s.kind(s.field(assign, "left")) != "identifier" || n.NamedChildCount() != 2 {
		return false
	}
	for _, key := range []string{"stdout", "stderr"} {
		value := s.dictValue(n, key)
		if s.kind(value) == "list" && value.NamedChildCount() == 0 {
			continue
		}
		if s.kind(value) != "call" || s.text(s.field(value, "function")) != "bytearray" || s.text(s.field(value, "arguments")) != "()" {
			return false
		}
	}
	name := s.text(s.field(assign, "left"))
	block := assign.Parent()
	if s.kind(block) == "expression_statement" {
		block = block.Parent()
	}
	if s.kind(block) != "block" {
		return false
	}
	piped, written, ambiguous := false, false, false
	var walk func(*gotreesitter.Node)
	walk = func(p *gotreesitter.Node) {
		if p == nil {
			return
		}
		if s.kind(p) == "call" {
			fn := s.field(p, "function")
			if p.EndByte() < n.StartByte() && s.text(fn) == "subprocess.Popen" {
				params := s.field(p, "arguments")
				if params == nil {
					return
				}
				pipe := map[string]bool{}
				for i := 0; i < params.NamedChildCount(); i++ {
					kw := params.NamedChild(i)
					if s.kind(kw) == "keyword_argument" && s.text(s.field(kw, "value")) == "subprocess.PIPE" {
						pipe[s.text(s.field(kw, "name"))] = true
					}
				}
				piped = piped || (pipe["stdout"] && pipe["stderr"])
			}
			container := s.field(fn, "object")
			method := s.text(s.field(fn, "attribute"))
			if p.StartByte() > n.EndByte() && (method == "extend" || method == "append") && s.kind(container) == "subscript" && s.text(s.field(container, "value")) == name {
				written = true
			}
		}
		if p.StartByte() > n.EndByte() && s.kind(p) == "identifier" && s.text(p) == name {
			switch s.kind(p.Parent()) {
			case "attribute":
				switch s.text(s.field(p.Parent(), "attribute")) {
				case "values", "items":
				default:
					ambiguous = true
				}
			case "subscript":
				if s.text(s.field(p.Parent(), "value")) != name {
					ambiguous = true
				}
			case "for_in_clause":
				if s.text(s.field(p.Parent(), "right")) != name {
					ambiguous = true
				}
			default:
				ambiguous = true
			}
		}
		for i := 0; i < p.NamedChildCount(); i++ {
			walk(p.NamedChild(i))
		}
	}
	walk(block)
	return piped && written && !ambiguous
}
