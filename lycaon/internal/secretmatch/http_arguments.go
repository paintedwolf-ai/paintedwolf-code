package secretmatch

import (
	"slices"
	"strconv"
	"strings"
)

// httpArgumentPart says whether an argument value leaves the host and in which
// part of the request. The zero value is undeclared: such a path is screened
// as both head and body data until the schema declares it.
type httpArgumentPart uint8

const (
	httpArgumentUndeclared httpArgumentPart = iota
	httpArgumentHead
	httpArgumentBody
	httpArgumentExempt
)

// httpArgumentNode is one schema property from the generated table. A node
// without children carries its declaration for its whole subtree; an array
// node takes one element index before its children.
type httpArgumentNode struct {
	part       httpArgumentPart
	when       *httpArgumentCondition
	secretSlot bool
	items      bool
	children   map[string]httpArgumentNode
}

// httpArgumentCondition limits egress by a sibling property: by default the
// sibling is present; with equals it equals that value ignoring case and
// surrounding space; with empty it is absent or the empty string.
type httpArgumentCondition struct {
	sibling string
	equals  string
	empty   bool
}

// httpArgumentPartAt resolves a JSON pointer into args against the declarations.
func httpArgumentPartAt(args map[string]any, path string) httpArgumentPart {
	node := httpArguments
	var parent, value any = nil, args
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for len(node.children) > 0 {
		if node.items {
			if len(parts) == 0 {
				return httpArgumentUndeclared
			}
			i, err := strconv.Atoi(parts[0])
			if err != nil {
				return httpArgumentUndeclared
			}
			value = arrayElement(value, i)
			parts = parts[1:]
		}
		if len(parts) == 0 {
			return httpArgumentUndeclared
		}
		child, ok := node.children[parts[0]]
		if !ok {
			return httpArgumentUndeclared
		}
		object, _ := value.(map[string]any)
		parent, value = object, object[parts[0]]
		node, parts = child, parts[1:]
	}
	if node.when != nil && !node.when.holds(parent) {
		return httpArgumentExempt
	}
	return node.part
}

func (c httpArgumentCondition) holds(parent any) bool {
	object, _ := parent.(map[string]any)
	sibling, present := object[c.sibling]
	if c.empty {
		return !present || sibling == ""
	}
	if !present {
		return false
	}
	if c.equals == "" {
		return true
	}
	text, _ := sibling.(string)
	return strings.EqualFold(strings.TrimSpace(text), c.equals)
}

func arrayElement(value any, i int) any {
	items, _ := value.([]any)
	if i < 0 || i >= len(items) {
		return nil
	}
	return items[i]
}

// HTTPArgumentConsumed reports whether the http_request argument at path is
// sent to the destination.
func HTTPArgumentConsumed(args map[string]any, path string) bool {
	return httpArgumentPartAt(args, path) != httpArgumentExempt
}

// HTTPBodyArgumentConsumed reports whether path names request body data.
func HTTPBodyArgumentConsumed(args map[string]any, path string) bool {
	part := httpArgumentPartAt(args, path)
	return part == httpArgumentBody || part == httpArgumentUndeclared
}

// HTTPHeaderArgumentConsumed reports whether path names request URL or header data.
func HTTPHeaderArgumentConsumed(args map[string]any, path string) bool {
	part := httpArgumentPartAt(args, path)
	return part == httpArgumentHead || part == httpArgumentUndeclared
}

// HTTPSecretSlots returns the argument paths the schema declares as secret
// reference slots, in secret-reference slot syntax ("headers.[].value").
func HTTPSecretSlots() []string {
	var out []string
	var walk func(node httpArgumentNode, path []string)
	walk = func(node httpArgumentNode, path []string) {
		if node.secretSlot {
			out = append(out, strings.Join(path, "."))
		}
		if node.items {
			path = append(path, "[]")
		}
		for name, child := range node.children {
			walk(child, append(slices.Clone(path), name))
		}
	}
	walk(httpArguments, nil)
	slices.Sort(out)
	return out
}
