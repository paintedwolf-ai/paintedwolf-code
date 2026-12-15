package providerboundary

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"gopkg.in/yaml.v3"
)

func evalWhenDoc(t *testing.T, yamlText string, doc *yaml.Node) invariants.Result {
	t.Helper()
	rule := invariants.Invariant{
		Name:    "test-check-when-value",
		Anchors: []invariants.Anchor{invariants.File("test.yaml")},
		Check: func(r *invariants.Run) {
			walkYAMLWhen(r, "test.yaml", doc)
		},
	}
	return invariants.Evaluate(invariantstest.Fixture(t, map[string]string{"test.yaml": yamlText}), rule)
}

func TestCheckWhenValueAllFormsAndCycleGuards(t *testing.T) {
	cases := []struct {
		name     string
		yamlText string
		wantHits int
	}{
		{
			name:     "scalar_forbidden",
			yamlText: "when: model_tier == 'large'\n",
			wantHits: 1,
		},
		{
			name:     "mapping_forbidden",
			yamlText: "when:\n  provider_kind: anthropic\n",
			wantHits: 1,
		},
		{
			name:     "sequence_of_mappings_forbidden",
			yamlText: "when:\n  - provider_kind: [anthropic]\n",
			wantHits: 1,
		},
		{
			name:     "alias_to_scalar_forbidden",
			yamlText: "base: &cond \"model_tier == 'large'\"\nwhen: *cond\n",
			wantHits: 1,
		},
		{
			name:     "alias_to_mapping_forbidden",
			yamlText: "base: &cond\n  provider_kind: anthropic\nwhen: *cond\n",
			wantHits: 1,
		},
		{
			name:     "aliased_outer_when_key_forbidden",
			yamlText: "key: &k when\n*k: model_tier == 'large'\n",
			wantHits: 1,
		},
		{
			name:     "merge_key_alias_forbidden",
			yamlText: "base: &cond\n  provider_kind: anthropic\nwhen:\n  <<: *cond\n",
			wantHits: 1,
		},
		{
			name:     "quoted_literal_merge_key_not_merged",
			yamlText: "base: &cond\n  provider_kind: anthropic\nwhen:\n  \"<<\": *cond\n",
			wantHits: 0,
		},
		{
			name:     "clean_sequence_allowed",
			yamlText: "when:\n  - status: [ready]\n",
			wantHits: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(tc.yamlText), &doc); err != nil {
				t.Fatalf("unmarshal yaml: %v", err)
			}
			res := evalWhenDoc(t, tc.yamlText, &doc)
			if res.Err != nil {
				t.Fatalf("evaluate failed: %v", res.Err)
			}
			if got := len(res.Violations); got != tc.wantHits {
				t.Fatalf("violations = %d (%v), want %d", got, res.Violations, tc.wantHits)
			}
		})
	}

	t.Run("document_node_value_checked", func(t *testing.T) {
		nested := &yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Value: "model_tier == 'large'", Line: 1},
			},
		}
		rule := invariants.Invariant{
			Name:    "test-doc-node",
			Anchors: []invariants.Anchor{invariants.File("test.yaml")},
			Check: func(r *invariants.Run) {
				checkWhenValue(r, "test.yaml", nested, map[*yaml.Node]bool{})
			},
		}
		res := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{"test.yaml": "ok: true\n"}), rule)
		if res.Err != nil || len(res.Violations) != 1 {
			t.Fatalf("document node violations = %d (err=%v), want 1", len(res.Violations), res.Err)
		}
	})

	t.Run("cyclic_alias_terminates", func(t *testing.T) {
		a := &yaml.Node{Kind: yaml.AliasNode}
		b := &yaml.Node{Kind: yaml.AliasNode, Alias: a}
		a.Alias = b

		cyclicKeyMap := &yaml.Node{
			Kind: yaml.MappingNode,
			Content: []*yaml.Node{
				a,
				{Kind: yaml.ScalarNode, Value: "x"},
			},
		}
		rule := invariants.Invariant{
			Name:    "test-cyclic-alias",
			Anchors: []invariants.Anchor{invariants.File("test.yaml")},
			Check: func(r *invariants.Run) {
				checkWhenValue(r, "test.yaml", a, map[*yaml.Node]bool{})
				checkWhenValue(r, "test.yaml", cyclicKeyMap, map[*yaml.Node]bool{})
			},
		}
		res := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{"test.yaml": "ok: true\n"}), rule)
		if res.Err != nil || len(res.Violations) != 0 {
			t.Fatalf("cyclic alias violations = %d (err=%v), want 0", len(res.Violations), res.Err)
		}
	})
}
