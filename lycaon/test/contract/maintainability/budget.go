// Package maintainability measures structural size across the checkout and
// holds each artifact a change touches to its category's limit.
package maintainability

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/test/contract/internal/sizebudget"
)

//go:embed categories.json
var categoriesJSON []byte

// suite is the maintainability suite as categories.json declares it; the budget scripts read the same file.
var suite, policyPath = func() (sizebudget.Suite, string) {
	var declared struct {
		Suites map[string]struct {
			Policy []string `json:"policy"`
		} `json:"suites"`
		Categories map[string]struct {
			Suite string `json:"suite"`
			sizebudget.Category
		} `json:"categories"`
	}
	if err := json.Unmarshal(categoriesJSON, &declared); err != nil {
		panic(fmt.Sprintf("maintainability categories: %v", err))
	}
	policy := declared.Suites["maintainability"].Policy
	if len(policy) != 1 {
		panic("maintainability categories declare one maintainability policy file")
	}
	out := sizebudget.Suite{Name: "maintainability", PolicyPath: policy[0], Categories: map[string]sizebudget.Category{}}
	for name, category := range declared.Categories {
		if category.Suite == "maintainability" {
			out.Categories[name] = category.Category
		}
	}
	return out, policy[0]
}()

func newMeasurements() sizebudget.Measurements {
	out := sizebudget.Measurements{}
	for name := range suite.Categories {
		out[name] = map[string]int{}
	}
	return out
}

// decodePolicy rejects unknown fields, unknown categories, duplicate keys,
// sizes that are not plain integers, and exceptions without a reason.
func decodePolicy(raw []byte) (sizebudget.Policy, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return sizebudget.Policy{}, fmt.Errorf("decode maintainability budgets: %w", err)
	}
	if len(document.Content) == 0 {
		return sizebudget.Policy{}, fmt.Errorf("maintainability budgets are empty")
	}
	if err := sizebudget.RequireIntegers(document.Content[0]); err != nil {
		return sizebudget.Policy{}, fmt.Errorf("maintainability budgets: %w", err)
	}
	var policy sizebudget.Policy
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&policy); err != nil {
		return sizebudget.Policy{}, fmt.Errorf("decode maintainability budgets: %w", err)
	}
	if err := policy.Validate(suite.CategoryNames()); err != nil {
		return sizebudget.Policy{}, fmt.Errorf("maintainability budgets: %w", err)
	}
	return policy, nil
}

// measureWorkingTree measures the checkout as it stands, tracked or not.
func measureWorkingTree(ctx context.Context, root string) (*inventory, error) {
	tree, err := openWorkingTree(root)
	if err != nil {
		return nil, err
	}
	sources, err := discoverSources(tree)
	if err != nil {
		return nil, err
	}
	return measure(ctx, tree, sources)
}

// touched decides which artifacts a change answers for: files it edited,
// directories it added files to or removed files from, and Go types whose
// declaration or methods it edited.
func touched(inv *inventory, change *sizebudget.ChangeSet) sizebudget.Touched {
	return func(category, id string) bool {
		switch category {
		case "source_directories", "test_directories":
			return change.TouchesDirectory(id)
		case "go_struct_fields":
			return touchesSpans(change, inv.declarations[id])
		case "go_receiver_methods", "go_receiver_lines":
			return touchesSpans(change, inv.methodSpans[id])
		default:
			return change.TouchesFile(id)
		}
	}
}

func touchesSpans(change *sizebudget.ChangeSet, spans []span) bool {
	for _, s := range spans {
		if change.TouchesLines(s.file, s.first, s.last) {
			return true
		}
	}
	return false
}

// artifactSources names the files each artifact is made from.
func artifactSources(inv *inventory) map[string]map[string][]string {
	out := map[string]map[string][]string{}
	for name, artifacts := range inv.measured {
		out[name] = map[string][]string{}
		for id := range artifacts {
			switch name {
			case "go_struct_fields", "go_receiver_methods", "go_receiver_lines":
				out[name][id] = inv.sources[id]
			default:
				out[name][id] = []string{id}
			}
		}
	}
	return out
}

// detail lists the files behind a Go type artifact, whose ID is not a path.
func detail(inv *inventory) func(sizebudget.Finding) []string {
	return func(f sizebudget.Finding) []string {
		var lines []string
		for _, file := range inv.sources[f.ID] {
			lines = append(lines, "source: "+file)
		}
		return lines
	}
}
