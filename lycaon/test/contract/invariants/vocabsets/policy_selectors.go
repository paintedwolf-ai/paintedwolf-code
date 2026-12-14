package vocabsets

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

type selectorProof struct {
	verified map[string]bool
	issues   []string
}

// A missing argument can only reject a required input. A bad handle can
// also reject a supplied optional input. Derive the selectors independently
// from the native tool group and the argument contracts, in both directions.
func policySelectors(r *invariants.Run) selectorProof {
	return invariants.Part(r.Corpus, "vocab-sets stock rejection selectors", func() (selectorProof, error) {
		result := selectorProof{verified: map[string]bool{}}
		const root = "lycaon/config/packs/painted-wolf/"
		const tools = root + "platform/tools/"
		var native nativemanifest.Config
		var classes struct {
			ToolClasses map[string][]string `yaml:"tool_classes"`
		}
		if err := yaml.Unmarshal(r.Bytes(tools+"native-tools.yaml"), &classes); err != nil {
			return result, err
		}
		if err := yaml.Unmarshal(r.Bytes(tools+"native-tools.yaml"), &native); err != nil {
			return result, err
		}
		schemas, err := toolschema.LoadSchemaDir(r.Path(tools + "schemas"))
		if err != nil {
			return result, err
		}
		for _, spec := range []struct {
			pack, group, arg, anchor string
			required                 bool
			rules                    []string
		}{
			{"browser", "terminal", "id", "tool.rejected", true, []string{"TERMINAL_ID_REQUIRED"}},
			{"browser", "terminal", "id", "tool.rejected", false, []string{"TERMINAL_NOT_FOUND"}},
			{"browser", "visual", "id", "tool.rejected", true, []string{"PAGE_ID_REQUIRED"}},
			{"security", "terminal", "", "tool.post_invoke", false, []string{"SANDBOX_TERMINAL_OPERATION_REFUSED"}},
			{"platform", "visual", "handle", "tool.rejected", false, []string{"RENDER_HANDLE_NOT_FOUND"}},
			{"platform", "", "delivery", "tool.rejected", false, []string{"WATCH_CONDITION_INVALID", "WATCH_WAKE_NOT_ALLOWED"}},
			{"platform", "", "variable", "tool.rejected", false, []string{"SECRET_VARIABLE_INVALID"}},
			{"scan-guidance", "scan_drilldown", "", "tool.rejected", false, []string{"SCAN_PROJECT_DIR_HOST"}},
			{"platform", "", "version_id", "tool.rejected", false, []string{"SOURCE_VERSION_NOT_FOUND", "SOURCE_VERSION_PATH_MISMATCH", "SOURCE_VERSION_UNAVAILABLE"}},
			{"scan-guidance", "", "scan_ids", "tool.rejected", false, []string{"SCAN_NOT_COMPLETE", "SCAN_NOT_FOUND"}},
		} {
			var want []string
			group := native.Native[spec.group]
			if spec.group == "scan_drilldown" {
				group = classes.ToolClasses[spec.group]
			}
			for tool, entry := range schemas.Tools {
				if spec.group != "" && !slices.Contains(group, tool) {
					continue
				}
				props, _ := entry.Schema["properties"].(map[string]any)
				if spec.arg == "variable" {
					secret, _ := props["secret"].(map[string]any)
					nested, _ := secret["properties"].(map[string]any)
					if props[spec.arg] == nil && nested[spec.arg] == nil {
						continue
					}
				} else if spec.arg != "" && props[spec.arg] == nil {
					continue
				}
				required, _ := entry.Schema["required"].([]any)
				if spec.required && !slices.Contains(required, any(spec.arg)) {
					continue
				}
				want = append(want, tool)
			}
			slices.Sort(want)
			for _, id := range spec.rules {
				file := root + spec.pack + "/policy/" + id + ".yaml"
				var rule struct {
					ID       string `yaml:"id"`
					On       string `yaml:"on"`
					Selector struct {
						Tools []string `yaml:"tools"`
					} `yaml:"selector"`
				}
				if err := yaml.Unmarshal(r.Bytes(file), &rule); err != nil {
					return result, fmt.Errorf("%s: %w", file, err)
				}
				got := rule.Selector.Tools
				slices.Sort(got)
				if len(want) == 0 || rule.ID != id || rule.On != spec.anchor || !slices.Equal(got, want) {
					result.issues = append(result.issues, fmt.Sprintf("%s: expected %s on %s selector %v from argument contracts, got %s on %s with %v", file, id, spec.anchor, want, rule.ID, rule.On, got))
					continue
				}
				result.verified[file] = true
			}
		}
		return result, nil
	})
}

func policySelectorsFollowSchemas(r *invariants.Run) {
	proof := policySelectors(r)
	for _, issue := range proof.issues {
		r.Report("%s", issue)
	}
	r.Expect(len(proof.verified), "stock rejection selectors")
}
