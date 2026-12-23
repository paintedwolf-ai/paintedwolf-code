package configtest

import (
	"io/fs"
	"testing"

	"github.com/lycaon/lycaon/config"
	"gopkg.in/yaml.v3"
)

// providerCapacityKey is the ship catalog block every staged provider kind
// catalog inherits; the loader refuses a ship catalog without it.
const providerCapacityKey = "provider_capacity"

// ShipProviders returns a staged provider kind catalog: doc plus the bundled
// provider_capacity block when doc declares none, so a test that stages only
// its providers keeps the shipped capacity schedule.
func ShipProviders(t testing.TB, doc string) string {
	t.Helper()
	var staged yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &staged); err != nil {
		t.Fatalf("parse staged provider catalog: %v", err)
	}
	root := documentMapping(t, &staged, "staged provider catalog")
	if mappingValue(root, providerCapacityKey) != nil {
		return doc
	}
	shipped, err := fs.ReadFile(config.Source(), config.Providers.String())
	if err != nil {
		t.Fatalf("read bundled provider catalog: %v", err)
	}
	var bundled yaml.Node
	if err := yaml.Unmarshal(shipped, &bundled); err != nil {
		t.Fatalf("parse bundled provider catalog: %v", err)
	}
	block := mappingValue(documentMapping(t, &bundled, "bundled provider catalog"), providerCapacityKey)
	if block == nil {
		t.Fatalf("bundled provider catalog has no %s block", providerCapacityKey)
	}
	root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: providerCapacityKey}, block)
	out, err := yaml.Marshal(&staged)
	if err != nil {
		t.Fatalf("render staged provider catalog: %v", err)
	}
	return string(out)
}

func documentMapping(t testing.TB, doc *yaml.Node, what string) *yaml.Node {
	t.Helper()
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		t.Fatalf("%s is not a YAML mapping", what)
	}
	return doc.Content[0]
}

func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
