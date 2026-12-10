package toolschema

import (
	"fmt"
	"slices"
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

// PathArgumentValues returns the string values in args that name files. With
// no entry, or an entry without path_arguments, every string value does.
// Otherwise a value counts when it lies under a declared path argument or
// under a key its object's properties do not define. Below a property whose
// schema lists no properties or items, the schema already defines the value.
func PathArgumentValues(entry *Entry, args map[string]any) []string {
	var out []string
	if entry == nil || entry.PathArguments == nil {
		appendStrings(&out, args)
		return out
	}
	walkPathArguments(entry.PathArguments, entry.Schema, nil, args, &out)
	return out
}

func walkPathArguments(declared []string, schema map[string]any, path []string, value any, out *[]string) {
	if slices.Contains(declared, strings.Join(path, ".")) && len(path) > 0 {
		appendStrings(out, value)
		return
	}
	switch typed := value.(type) {
	case map[string]any:
		props, ok := schema["properties"].(map[string]any)
		if !ok {
			return
		}
		for key, child := range typed {
			childSchema, defined := props[key].(map[string]any)
			if !defined {
				appendStrings(out, child)
				continue
			}
			walkPathArguments(declared, childSchema, append(slices.Clone(path), key), child, out)
		}
	case []any:
		items, ok := schema["items"].(map[string]any)
		if !ok {
			return
		}
		for _, child := range typed {
			walkPathArguments(declared, items, append(slices.Clone(path), EgressItems), child, out)
		}
	}
}

func appendStrings(out *[]string, value any) {
	switch typed := value.(type) {
	case string:
		if typed != "" {
			*out = append(*out, typed)
		}
	case []string:
		for _, item := range typed {
			appendStrings(out, item)
		}
	case []any:
		for _, item := range typed {
			appendStrings(out, item)
		}
	case map[string]any:
		for _, item := range typed {
			appendStrings(out, item)
		}
	}
}
