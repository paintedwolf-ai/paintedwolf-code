package vocabsets

import (
	"fmt"
	"slices"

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
		var native struct {
			Native      map[string][]string `yaml:"native"`
			ToolClasses map[string][]string `yaml:"tool_classes"`
			Families    map[string][]string `yaml:"families"`
		}
		if err := yaml.Unmarshal(r.Bytes(tools+"native-tools.yaml"), &native); err != nil {
			return result, err
		}
		schemas, err := toolschema.LoadSchemaDir(r.Path(tools + "schemas"))
		if err != nil {
			return result, err
		}
		// Output and transport effects can arrive with either the program
		// invocation or its later output. A terminal has its own call family.
		classes := native.ToolClasses
		results := slices.Clone(classes["program_execution"])
		for _, control := range native.Families["command_job"] {
			if slices.Contains(classes["polls_work"], control) {
				results = append(results, control)
			}
		}
		inputs := slices.Clone(classes["command_surface"])
		for _, control := range native.Families["terminal"] {
			entry, ok := schemas.Tools[control]
			if !ok {
				return result, fmt.Errorf("missing terminal control %q", control)
			}
			props, _ := entry.Schema["properties"].(map[string]any)
			if props["input"] != nil {
				inputs = append(inputs, control)
			}
		}
		roles := map[string][]string{
			"command_result":             results,
			"command_or_terminal_result": slices.Concat(results, native.Native["terminal"]),
			"command_or_terminal_input":  inputs,
		}
		for _, spec := range []struct {
			pack, group, arg, anchor string
			required                 bool
			rules                    []string
		}{
			{"security", "overlay_promote", "", "tool.rejected", false, []string{"OVERLAY_PROMOTE_NOT_PENDING"}},
			{"security", "command_or_terminal_result", "", "tool.post_invoke", false, []string{"REMOTE_PACKAGE_EXECUTION_DESTINATION_DENIED", "SANDBOX_BOUNDARY_REFUSED"}},
			{"security", "command_or_terminal_input", "", "tool.rejected", false, []string{"SECRET_USE_SERVICE_INVALID", "SECRET_USE_WITHOUT_REFERENCE"}},
			{"platform", "command_surface", "", "tool.rejected", false, []string{"COMMAND_REDIRECTION_UNSUPPORTED", "CWD_NOT_DIRECTORY", "CWD_OUT_OF_SCOPE", "CWD_SCRATCH_NOT_VERIFICATION", "REMOTE_PACKAGE_EXECUTION_CAPABILITY_DENIED"}},
			{"security", "command_surface", "", "tool.rejected", false, []string{"HOST_RESOURCE_POLICY_DENIED"}},
			{"platform", "command_result", "", "tool.rejected", false, []string{"COMMAND_OUTPUT_SCREEN_LIMIT"}},
			{"platform", "command_result", "", "tool.post_invoke", false, []string{"COMMAND_SETTLED_PROCESSES", "GIT_SSH_TRANSPORT_DENIED", "GIT_SSH_TRANSPORT_DIAL_FAILED", "GIT_SSH_TRANSPORT_LEASE_ENDED", "GIT_SSH_TRANSPORT_SETUP_FAILED"}},
			{"security", "command_result", "", "tool.post_invoke", false, []string{"SANDBOX_TERMINAL_PATH_REFUSED", "SSH_AGENT_UNAVAILABLE", "SSH_HOST_KEY_CHANGED", "SSH_HOST_KEY_UNVERIFIED", "SSH_REMOTE_AUTH_REJECTED"}},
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
			if role, ok := roles[spec.group]; ok {
				group = role
			} else if class, ok := classes[spec.group]; ok {
				group = class
			}
			for _, name := range group {
				if _, ok := schemas.Tools[name]; !ok {
					result.issues = append(result.issues, fmt.Sprintf("missing tool schema for %s member %s", spec.group, name))
				}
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
