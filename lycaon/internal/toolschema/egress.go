package toolschema

import (
	"fmt"
	"strings"
)

// Egress declarations are host metadata on schema properties. Parsing removes
// them from the schema the model reads and keeps them in Entry.Egress; the
// generated HTTP argument table in secretmatch derives from them.
const (
	EgressKey     = "x-paintedwolf-egress"
	EgressPartKey = "x-paintedwolf-egress-part"
	EgressWhenKey = "x-paintedwolf-egress-when"
	// EgressSecretSlotKey marks an egress argument a guest request may fill
	// with a secret reference the host resolves.
	EgressSecretSlotKey = "x-paintedwolf-egress-secret-slot"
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
	Egress     bool
	Part       string
	When       *EgressCondition
	SecretSlot bool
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
			return nil, fmt.Errorf("%s: %s is declared on schema properties only", name, EgressKey)
		}
		if declared != "" {
			return nil, fmt.Errorf("%s: %s is already declared by %s", name, EgressKey, declared)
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
		case key == EgressKey || key == EgressPartKey || key == EgressWhenKey || key == EgressSecretSlotKey:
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
		return fmt.Errorf("%s: %s is declared on schema properties only", name, EgressKey)
	}
	return nil
}

func parseEgress(node map[string]any) (ArgumentEgress, bool, error) {
	raw, has := node[EgressKey]
	rawPart, hasPart := node[EgressPartKey]
	rawWhen, hasWhen := node[EgressWhenKey]
	rawSlot, hasSlot := node[EgressSecretSlotKey]
	if !has {
		if hasPart || hasWhen || hasSlot {
			return ArgumentEgress{}, false, fmt.Errorf("%s, %s and %s need %s", EgressPartKey, EgressWhenKey, EgressSecretSlotKey, EgressKey)
		}
		return ArgumentEgress{}, false, nil
	}
	egress, ok := raw.(bool)
	if !ok {
		return ArgumentEgress{}, true, fmt.Errorf("%s must be true or false", EgressKey)
	}
	if !egress {
		if hasPart || hasWhen || hasSlot {
			return ArgumentEgress{}, true, fmt.Errorf("an argument with %s: false declares no %s, %s or %s", EgressKey, EgressPartKey, EgressWhenKey, EgressSecretSlotKey)
		}
		return ArgumentEgress{}, true, nil
	}
	secretSlot, ok := rawSlot.(bool)
	if hasSlot && (!ok || !secretSlot) {
		return ArgumentEgress{}, true, fmt.Errorf("%s must be true when declared", EgressSecretSlotKey)
	}
	part, _ := rawPart.(string)
	if part != EgressPartHead && part != EgressPartBody {
		return ArgumentEgress{}, true, fmt.Errorf("%s must be %s or %s", EgressPartKey, EgressPartHead, EgressPartBody)
	}
	decl := ArgumentEgress{Egress: true, Part: part, SecretSlot: secretSlot}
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
		return nil, fmt.Errorf("%s must be an object", EgressWhenKey)
	}
	var when EgressCondition
	for key, value := range fields {
		if key == "empty" {
			if value != true {
				return nil, fmt.Errorf("%s.empty must be true", EgressWhenKey)
			}
			when.Empty = true
			continue
		}
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s.%s must be a non-empty string", EgressWhenKey, key)
		}
		switch key {
		case "sibling":
			when.Sibling = text
		case "equals":
			when.Equals = text
		default:
			return nil, fmt.Errorf("%s: unknown key %q", EgressWhenKey, key)
		}
	}
	if when.Sibling == "" {
		return nil, fmt.Errorf("%s needs sibling", EgressWhenKey)
	}
	if when.Empty && when.Equals != "" {
		return nil, fmt.Errorf("%s declares equals or empty, not both", EgressWhenKey)
	}
	return &when, nil
}
