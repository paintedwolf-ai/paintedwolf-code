package oar

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

// FP02 acceptance: ROOT_NOT_ATTACHED branches its fix and instead copy on
// paintedwolf.address_in_command (variables for command source, @labels for fields).
func TestFP02RootNotAttachedPolicyBranchesOnAddressInCommand(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "NewLoader", err)
	policyDir := filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "policy")
	rs, err := loader.LoadDir(extpacks.OnDisk(policyDir))
	testutil.FailErr(t, "LoadDir", err)

	pipeline := NewGuardPipeline(rs, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)

	eval := func(tool string, occ map[string]any) *Decision {
		t.Helper()
		gc := NewGuardContext()
		gc.Invocation.Tool = tool
		gc.ObservedRejectCode = policycode.RootNotAttached
		gc.ObservationData = occ
		res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
		testutil.FailErr(t, "EvaluateBlock", err)
		if res == nil || res.Decision == nil || res.Decision.Code != policycode.RootNotAttached {
			t.Fatalf("ROOT_NOT_ATTACHED did not fire; res = %+v", res)
		}
		return res.Decision
	}

	fieldDec := eval("summarize", map[string]any{
		"rejection_code":            "ROOT_NOT_ATTACHED",
		"path":                      "@web/src/main.go",
		"root_label":                "web",
		"root_status":               "removed",
		"attached_folders":          []string{"@api (session folder)"},
		"attached_folder_variables": []string{"$api (session folder)"},
		"address_in_command":        false,
	})
	if !strings.Contains(fieldDec.Copy["fix"], "@api (session folder)") || !strings.Contains(fieldDec.Copy["instead"], "@label") {
		t.Fatalf("field ROOT_NOT_ATTACHED copy = %+v", fieldDec.Copy)
	}
	if strings.Contains(fieldDec.Copy["fix"], "$api") {
		t.Fatalf("field ROOT_NOT_ATTACHED fix must not name variables: %q", fieldDec.Copy["fix"])
	}

	cmdDec := eval("command", map[string]any{
		"rejection_code":            "ROOT_NOT_ATTACHED",
		"path":                      "$web/src/main.go",
		"root_label":                "web",
		"root_status":               "removed",
		"attached_folders":          []string{"@api (session folder)", "@scratch"},
		"attached_folder_variables": []string{"$api (session folder)", "$scratch"},
		"address_in_command":        true,
	})
	if !strings.Contains(cmdDec.Copy["fix"], "$api (session folder)") || !strings.Contains(cmdDec.Copy["fix"], "$scratch") || !strings.Contains(cmdDec.Copy["instead"], "$variable") {
		t.Fatalf("command ROOT_NOT_ATTACHED copy = %+v", cmdDec.Copy)
	}
	if strings.Contains(cmdDec.Copy["fix"], "@api") || strings.Contains(cmdDec.Copy["fix"], "@label") {
		t.Fatalf("command ROOT_NOT_ATTACHED fix must not name @labels: %q", cmdDec.Copy["fix"])
	}

	t.Logf("FIELD RENDER:\n  what: %s\n  cause: %s\n  fix: %s\n  instead: %s", fieldDec.Copy["what"], fieldDec.Copy["cause"], fieldDec.Copy["fix"], fieldDec.Copy["instead"])
	t.Logf("COMMAND RENDER:\n  what: %s\n  cause: %s\n  fix: %s\n  instead: %s", cmdDec.Copy["what"], cmdDec.Copy["cause"], cmdDec.Copy["fix"], cmdDec.Copy["instead"])
}
