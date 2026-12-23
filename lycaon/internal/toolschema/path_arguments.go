package toolschema

import (
	"fmt"
	"slices"
	"strings"
)

// ArgumentPath records how a schema declares an argument.
type ArgumentPath struct {
	Required     bool
	ThroughItems bool
}

// SaveAsArgument is the optional argument the host adds to a tool whose entry
// declares save_as. It is absent from that entry's schema.
const SaveAsArgument = "save_as"

// DeclaredArgument follows explicit properties and array item segments, and
// finds the argument the host adds to a save_as producer.
func (e Entry) DeclaredArgument(path string) (ArgumentPath, bool) {
	if path == SaveAsArgument && e.SaveAs {
		return ArgumentPath{}, true
	}
	node := e.Schema
	facts := ArgumentPath{Required: true}
	for _, segment := range strings.Split(path, ".") {
		if segment == EgressItems {
			facts.ThroughItems = true
			facts.Required = false
			node, _ = node["items"].(map[string]any)
		} else {
			keys, _ := node["required"].([]any)
			facts.Required = facts.Required && slices.Contains(keys, any(segment))
			props, _ := node["properties"].(map[string]any)
			node, _ = props[segment].(map[string]any)
		}
		if node == nil {
			return ArgumentPath{}, false
		}
	}
	return facts, true
}

func (e Entry) checkPathArguments() error {
	for _, path := range e.PathArguments {
		if _, ok := e.DeclaredArgument(path); !ok {
			return fmt.Errorf("path_arguments: %q is not a schema argument", path)
		}
	}
	return nil
}

// PathArgumentValues visits declared endpoints in declaration order.
func PathArgumentValues(declared []string, args map[string]any) []string {
	var out []string
	for _, path := range declared {
		appendPathValues(&out, strings.Split(path, "."), args)
	}
	return out
}

func appendPathValues(out *[]string, path []string, value any) {
	if len(path) > 0 {
		if path[0] == EgressItems {
			items, _ := value.([]any)
			for _, item := range items {
				appendPathValues(out, path[1:], item)
			}
		} else {
			object, _ := value.(map[string]any)
			appendPathValues(out, path[1:], object[path[0]])
		}
		return
	}
	switch v := value.(type) {
	case string:
		if v != "" {
			*out = append(*out, v)
		}
	case []string:
		for _, item := range v {
			appendPathValues(out, nil, item)
		}
	case []any:
		for _, item := range v {
			appendPathValues(out, nil, item)
		}
	}
}
