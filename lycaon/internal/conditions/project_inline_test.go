package conditions_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/toolscope"
)

// TestNoFolderAllowlistAndRootRequiredCallsAcrossCatalog verifies the
// tool_requires_project_roots predicate across the surviving catalog, the
// authoritative retired-tool inventory, and an unknown control.
//
// Satisfying tool_requires_project_roots == false means only that the tool
// does not require an attached project root; general permission to invoke the
// tool remains governed by profile, posture, and surface policy.
func TestNoFolderAllowlistAndRootRequiredCallsAcrossCatalog(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "build conditions", err)
	allow, err := toolscope.NoFolderAllowlist()
	testutil.FailErr(t, "load no_folder_allowlist", err)
	if len(allow) == 0 {
		t.Fatal("no_folder_allowlist is empty")
	}
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)

	argVariants := []map[string]any{
		nil,
		{"content": "inline text", "task": "summarize"},
		{"path": "README.md", "query": "status"},
	}

	for _, tool := range allow {
		for _, args := range argVariants {
			got, evalErr := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{
				ToolName:         tool,
				ToolArgs:         args,
				ProjectRootCount: 0,
			})
			testutil.FailErr(t, "evaluate allowlisted tool "+tool, evalErr)
			if got {
				t.Errorf("allowlisted tool %q with args=%v requires project roots at 0 roots", tool, args)
			}
		}
	}

	// Every surviving catalog tool outside no_folder_allowlist (including
	// file-oriented tools such as read, write, command, verify) requires roots
	// regardless of arguments.
	allTools := cfg.AllTools()
	deniedCount := 0
	for _, tool := range allTools {
		if slices.Contains(allow, tool) {
			continue
		}
		deniedCount++
		for _, args := range argVariants {
			got, evalErr := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{
				ToolName:         tool,
				ToolArgs:         args,
				ProjectRootCount: 0,
			})
			testutil.FailErr(t, "evaluate root-required tool "+tool, evalErr)
			if !got {
				t.Errorf("catalog tool %q (off no_folder_allowlist) with args=%v did not require project roots", tool, args)
			}
		}
	}
	if deniedCount == 0 {
		t.Fatal("expected at least one root-required tool in the surviving catalog")
	}

	// Retired tools from the authoritative retirement catalog (not on the
	// surviving allowlist) must require project roots even with inline args.
	repoRoot := filepath.Dir(configlayout.FindModuleRoot())
	raw, err := os.ReadFile(filepath.Join(repoRoot, "schemas", "agent-public-retirements.json"))
	testutil.FailErr(t, "read retirement catalog", err)
	var catalog struct {
		Vocabularies struct {
			Tools map[string]json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	testutil.FailErr(t, "decode retirement catalog", json.Unmarshal(raw, &catalog))
	if len(catalog.Vocabularies.Tools) == 0 {
		t.Fatal("retirement catalog has no retired tools")
	}
	for retired := range catalog.Vocabularies.Tools {
		if slices.Contains(allow, retired) {
			t.Errorf("retired tool %q is still present on no_folder_allowlist", retired)
			continue
		}
		for _, args := range argVariants {
			got, evalErr := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{
				ToolName:         retired,
				ToolArgs:         args,
				ProjectRootCount: 0,
			})
			testutil.FailErr(t, "evaluate retired tool "+retired, evalErr)
			if !got {
				t.Errorf("retired tool %q with args=%v did not require project roots", retired, args)
			}
		}
	}

	// One genuinely unknown control must fail closed to requiring roots.
	const unknownControl = "unlisted_unknown_tool_control"
	for _, args := range argVariants {
		got, evalErr := reg.Evaluate("tool_requires_project_roots", conditions.EvalContext{
			ToolName:         unknownControl,
			ToolArgs:         args,
			ProjectRootCount: 0,
		})
		testutil.FailErr(t, "evaluate unknown control", evalErr)
		if !got {
			t.Errorf("unknown tool %q with args=%v did not require project roots", unknownControl, args)
		}
	}
}
