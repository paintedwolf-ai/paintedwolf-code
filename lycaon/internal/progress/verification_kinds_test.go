package progress

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The update_progress tool schema offers exactly the artifact and check kinds
// verification declares, and every declared check names its adapter.
func TestVerificationKindsMatchTheToolSchema(t *testing.T) {
	data, err := config.Read(config.ToolSchemasDir.Join("update_progress.yaml"))
	testutil.FailErr(t, "config.Read failed", err)
	var schema any
	if err := yaml.Unmarshal(data, &schema); err != nil {
		testutil.FailErr(t, "unmarshal YAML document", err)
	}
	var artifacts, predicates []string
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			for key, child := range value {
				if object, ok := child.(map[string]any); ok && (key == "artifact" || key == "predicate") {
					if properties, ok := object["properties"].(map[string]any); ok {
						if kind, ok := properties["kind"].(map[string]any); ok {
							for _, raw := range kind["enum"].([]any) {
								if key == "artifact" {
									artifacts = append(artifacts, raw.(string))
								} else {
									predicates = append(predicates, raw.(string))
								}
							}
						}
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(schema)
	declaredArtifacts := make([]string, 0, len(verificationArtifactKinds))
	for _, kind := range verificationArtifactKinds {
		declaredArtifacts = append(declaredArtifacts, string(kind))
	}
	declaredPredicates := []string{}
	for kind := range verificationPredicates {
		declaredPredicates = append(declaredPredicates, string(kind))
		if verificationPredicates[kind].method == "" || verificationPredicates[kind].unobserved == "" {
			t.Errorf("check %q declares no adapter or unobserved reason", kind)
		}
	}
	for _, list := range [][]string{artifacts, predicates, declaredArtifacts, declaredPredicates} {
		slices.Sort(list)
	}
	artifacts, predicates = slices.Compact(artifacts), slices.Compact(predicates)
	if !slices.Equal(artifacts, declaredArtifacts) || !slices.Equal(predicates, declaredPredicates) {
		t.Fatalf("schema offers artifacts %v and checks %v; verification declares %v and %v", artifacts, predicates, declaredArtifacts, declaredPredicates)
	}
}
