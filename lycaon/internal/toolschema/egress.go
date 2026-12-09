package toolschema

import (
	"fmt"
	"strings"
)

// Egress declarations are host metadata on schema properties. Parsing removes
// them from the schema the model reads and keeps them in Entry.Egress; the
// generated HTTP argument table in secretmatch derives from them.
const (
	egressKey     = "x-paintedwolf-egress"
	egressPartKey = "x-paintedwolf-egress-part"
	egressWhenKey = "x-paintedwolf-egress-when"
)

// Request parts an egress argument is sent in.
const (
	EgressPartHead = "head" // request target or header
	EgressPartBody = "body"
)

// EgressItems is the path segment standing for every element of an array.
const EgressItems = "[]"

// ArgumentEgress is one property's declaration; it covers the property's subtree.
type ArgumentEgress struct {
	Egress bool
	Part   string
	When   *EgressCondition
}

// EgressCondition limits egress by a sibling property: by default the sibling
// is present; with Equals it equals that value ignoring case and surrounding
// space; with Empty it is absent or the empty string.
type EgressCondition struct {
	Sibling string
	Equals  string
	Empty   bool
}

// EgressPath joins argument path segments; EgressItems stands for array elements.
func EgressPath(segments ...string) string {
	return strings.Join(segments, ".")
}

// extractEgress returns schema without egress keys and the declarations keyed
// by EgressPath. Only properties may declare, and not beneath a declared one.
func extractEgress(schema map[string]any) (map[string]any, map[string]ArgumentEgress, error) {
	if schema == nil {
		return nil, nil, nil
	}
	if err := refuseEgress(schema, "schema"); err != nil {
		return nil, nil, err
	}
	out := map[string]ArgumentEgress{}
	clean := make(map[string]any, len(schema))
	for key, child := range schema {
		var walked any
		var err error
		if props, ok := child.(map[string]any); ok && key == "properties" {
			walked, err = egressWalkProperties(props, nil, "", out)
		} else {
			walked, err = egressWalk(child, nil, false, "", out)
		}
		if err != nil {
			return nil, nil, err
		}
		clean[key] = walked
	}
	if len(out) == 0 {
		out = nil
	}
	return clean, out, nil
}

func egressWalk(value any, path []string, property bool, declared string, out map[string]ArgumentEgress) (any, error) {
	switch v := value.(type) {
	case []any:
		copied := make([]any, len(v))
		for i, item := range v {
			child, err := egressWalk(item, path, false, declared, out)
			if err != nil {
				return nil, err
			}
			copied[i] = child
		}
		return copied, nil
	case map[string]any:
		return egressWalkObject(v, path, property, declared, out)
	default:
		return value, nil
	}
}

func egressWalkObject(node map[string]any, path []string, property bool, declared string, out map[string]ArgumentEgress) (any, error) {
	name := EgressPath(path...)
	decl, has, err := parseEgress(node)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if has {
		if !property {
			return nil, fmt.Errorf("%s: %s is declared on schema properties only", name, egressKey)
		}
		if declared != "" {
			return nil, fmt.Errorf("%s: %s is already declared by %s", name, egressKey, declared)
		}
		out[name] = decl
		declared = name
	}
	// Argument paths continue through a property's properties or array
	// items; anything else is opaque.
	copied := make(map[string]any, len(node))
	for key, child := range node {
		var walked any
		props, isProps := child.(map[string]any)
		switch {
		case key == egressKey || key == egressPartKey || key == egressWhenKey:
			continue
		case key == "properties" && property && isProps:
			walked, err = egressWalkProperties(props, path, declared, out)
		case key == "items" && property && isProps:
			walked, err = egressWalkItems(props, append(append([]string(nil), path...), EgressItems), declared, out)
		default:
			walked, err = egressWalk(child, path, false, declared, out)
		}
		if err != nil {
			return nil, err
		}
		copied[key] = walked
	}
	return copied, nil
}

// egressWalkItems walks an array property's element schema: its properties
// may declare, the element itself may not.
func egressWalkItems(items map[string]any, path []string, declared string, out map[string]ArgumentEgress) (any, error) {
	if err := refuseEgress(items, EgressPath(path...)); err != nil {
		return nil, err
	}
	copied := make(map[string]any, len(items))
	for key, child := range items {
		var walked any
		var err error
		if props, ok := child.(map[string]any); ok && key == "properties" {
			walked, err = egressWalkProperties(props, path, declared, out)
		} else {
			walked, err = egressWalk(child, path, false, declared, out)
		}
		if err != nil {
			return nil, err
		}
		copied[key] = walked
	}
	return copied, nil
}

func egressWalkProperties(props map[string]any, path []string, declared string, out map[string]ArgumentEgress) (map[string]any, error) {
	walked := make(map[string]any, len(props))
	for prop, schema := range props {
		child, err := egressWalk(schema, append(append([]string(nil), path...), prop), true, declared, out)
		if err != nil {
			return nil, err
		}
		walked[prop] = child
	}
	return walked, nil
}

// refuseEgress fails for a node that may not declare egress but does.
func refuseEgress(node map[string]any, name string) error {
	_, has, err := parseEgress(node)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if has {
		return fmt.Errorf("%s: %s is declared on schema properties only", name, egressKey)
	}
	return nil
}

func parseEgress(node map[string]any) (ArgumentEgress, bool, error) {
	raw, has := node[egressKey]
	rawPart, hasPart := node[egressPartKey]
	rawWhen, hasWhen := node[egressWhenKey]
	if !has {
		if hasPart || hasWhen {
			return ArgumentEgress{}, false, fmt.Errorf("%s and %s need %s", egressPartKey, egressWhenKey, egressKey)
		}
		return ArgumentEgress{}, false, nil
	}
	egress, ok := raw.(bool)
	if !ok {
		return ArgumentEgress{}, true, fmt.Errorf("%s must be true or false", egressKey)
	}
	if !egress {
		if hasPart || hasWhen {
			return ArgumentEgress{}, true, fmt.Errorf("an argument with %s: false declares no %s or %s", egressKey, egressPartKey, egressWhenKey)
		}
		return ArgumentEgress{}, true, nil
	}
	part, _ := rawPart.(string)
	if part != EgressPartHead && part != EgressPartBody {
		return ArgumentEgress{}, true, fmt.Errorf("%s must be %s or %s", egressPartKey, EgressPartHead, EgressPartBody)
	}
	decl := ArgumentEgress{Egress: true, Part: part}
	if hasWhen {
		when, err := parseEgressCondition(rawWhen)
		if err != nil {
			return ArgumentEgress{}, true, err
		}
		decl.When = when
	}
	return decl, true, nil
}

func parseEgressCondition(raw any) (*EgressCondition, error) {
	fields, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", egressWhenKey)
	}
	var when EgressCondition
	for key, value := range fields {
		if key == "empty" {
			if value != true {
				return nil, fmt.Errorf("%s.empty must be true", egressWhenKey)
			}
			when.Empty = true
			continue
		}
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s.%s must be a non-empty string", egressWhenKey, key)
		}
		switch key {
		case "sibling":
			when.Sibling = text
		case "equals":
			when.Equals = text
		default:
			return nil, fmt.Errorf("%s: unknown key %q", egressWhenKey, key)
		}
	}
	if when.Sibling == "" {
		return nil, fmt.Errorf("%s needs sibling", egressWhenKey)
	}
	if when.Empty && when.Equals != "" {
		return nil, fmt.Errorf("%s declares equals or empty, not both", egressWhenKey)
	}
	return &when, nil
}
