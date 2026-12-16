package hintregistry

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolschema"
	"gopkg.in/yaml.v3"
)

const selectorTerms = "x-paintedwolf-tools"

// SelectorCatalog binds policy selectors to callable tools.
type SelectorCatalog struct {
	Manifest nativemanifest.Config
	Schemas  map[string]toolschema.Entry
}

// Installed schemas and profile filters cannot change a stock rule's scope.
var embeddedSelectors = sync.OnceValues(func() (SelectorCatalog, error) {
	catalog := SelectorCatalog{Schemas: make(map[string]toolschema.Entry)}
	data, err := config.ReadEmbedded(config.NativeTools)
	if err != nil {
		return catalog, err
	}
	if err := config.DecodeYAML(data, &catalog.Manifest); err != nil {
		return catalog, err
	}
	for name := range catalog.Manifest.Owner {
		raw, err := config.ReadEmbedded(config.ToolSchemasDir.Join(name + ".yaml"))
		if err != nil {
			return catalog, err
		}
		entry, err := toolschema.ParseEntry(name, raw)
		if err != nil {
			return catalog, err
		}
		catalog.Schemas[name] = entry
	}
	return catalog, nil
})

func resolveStockSelector(raw map[string]any, body []byte, trusted bool) ([]byte, error) {
	selector, _ := raw["selector"].(map[string]any)
	if _, ok := selector[selectorTerms]; !ok {
		return body, nil
	}
	if !trusted {
		return nil, ErrNonStockHostProperty
	}
	if raw["spec_version"] == nil {
		return nil, fmt.Errorf("%s requires a stock OAR rule", selectorTerms)
	}
	catalog, err := embeddedSelectors()
	if err != nil {
		return nil, err
	}
	if err := catalog.Lower(raw); err != nil {
		return nil, err
	}
	return yaml.Marshal(raw)
}

// Lower replaces a stock union of terms with the OAR tools clause.
func (c SelectorCatalog) Lower(rule map[string]any) error {
	selector, _ := rule["selector"].(map[string]any)
	value, ok := selector[selectorTerms]
	if !ok {
		return nil
	}
	terms, _ := value.([]any)
	if len(selector) != 1 || len(terms) == 0 {
		return fmt.Errorf("%s must be the only clause and contain one or more terms", selectorTerms)
	}
	names := map[string]bool{}
	for i, raw := range terms {
		term, _ := raw.(map[string]any)
		members, err := c.members(term)
		if err != nil {
			return fmt.Errorf("%s term %d: %w", selectorTerms, i+1, err)
		}
		for _, name := range members {
			names[name] = true
		}
	}
	rule["selector"] = map[string]any{"tools": slices.Sorted(maps.Keys(names))}
	return nil
}

func (c SelectorCatalog) members(term map[string]any) ([]string, error) {
	var groups [][]string
	var argument string
	for key, raw := range term {
		value, ok := raw.(string)
		if key == "required" {
			continue
		}
		if !ok || value == "" {
			return nil, fmt.Errorf("expected a nonempty %s", key)
		}
		var group []string
		switch key {
		case "class":
			group = c.Manifest.ToolClasses[value]
		case "family":
			group = c.Manifest.Families[value]
		case "native":
			group = c.Manifest.Native[value]
		case "argument":
			argument = value
			continue
		default:
			return nil, fmt.Errorf("unknown tool selector %q", key)
		}
		if len(group) == 0 {
			return nil, fmt.Errorf("unknown or empty %s %q", key, value)
		}
		for _, name := range group {
			if _, ok := c.Schemas[name]; !ok {
				return nil, fmt.Errorf("%s %q includes undeclared tool %q", key, value, name)
			}
		}
		groups = append(groups, group)
	}
	required, _ := term["required"].(bool)
	if _, set := term["required"]; set && (!required || argument == "") {
		return nil, fmt.Errorf("required must be true and accompany an argument")
	}
	if argument == "" && len(groups) == 0 {
		return nil, fmt.Errorf("empty tool selector")
	}
	var matches []string
	for name, entry := range c.Schemas {
		if slices.ContainsFunc(groups, func(group []string) bool { return !slices.Contains(group, name) }) {
			continue
		}
		if argument == "" || acceptsArgument(entry.Schema, argument, required) {
			matches = append(matches, name)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no callable tool matches")
	}
	return matches, nil
}

func acceptsArgument(schema map[string]any, path string, required bool) bool {
	for _, name := range strings.Split(path, ".") {
		if required {
			keys, _ := schema["required"].([]any)
			if !slices.Contains(keys, any(name)) {
				return false
			}
		}
		properties, _ := schema["properties"].(map[string]any)
		schema, _ = properties[name].(map[string]any)
		if schema == nil {
			return false
		}
	}
	return true
}
