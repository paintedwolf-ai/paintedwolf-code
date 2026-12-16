package toolschema

import (
	"fmt"
	"strings"
)

// checkPathArguments requires every declared path argument to name a schema
// property, with EgressItems standing for array elements.
func (e Entry) checkPathArguments() error {
	for _, path := range e.PathArguments {
		node := e.Schema
		for _, segment := range strings.Split(path, ".") {
			if segment == EgressItems {
				node, _ = node["items"].(map[string]any)
			} else {
				props, _ := node["properties"].(map[string]any)
				node, _ = props[segment].(map[string]any)
			}
			if node == nil {
				return fmt.Errorf("path_arguments: %q is not a schema argument", path)
			}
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
