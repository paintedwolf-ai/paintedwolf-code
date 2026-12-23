package invariants_test

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/rules"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Every bundled posture rule declares a denial. The loader rejects an
// incomplete or unknown action before a matching rule can decide a call.
func TestPostureRulesRequireDeclaredDenials(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join(contractcheck.RepoRoot(t), "lycaon/config/packs/painted-wolf/platform/host/posture-rules/*.yaml"))
	contractcheck.FailErr(t, "list posture rules", err)
	checked := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		contractcheck.FailErr(t, "read posture rules", err)
		cfg, err := rules.DecodeRulesConfig(data)
		contractcheck.FailErr(t, "decode "+file, err)
		for _, rule := range cfg.Rules {
			checked++
			deny := rule.Then.Deny
			for _, action := range []any{
				nil, false, "deny", []string{"deny"}, map[string]any{},
				map[string]any{"undeclared": deny},
				map[string]any{"deny": nil},
				map[string]any{"deny": true},
				map[string]any{"deny": map[string]string{"code": deny.Code}},
				map[string]any{"deny": map[string]string{"message": deny.Message}},
				map[string]any{"deny": deny, "undeclared": true},
			} {
				entry := map[string]any{"id": rule.ID, "when": rule.When, "then": action}
				data, err := yaml.Marshal(map[string]any{"rules": []any{entry}})
				contractcheck.FailErr(t, "encode rule", err)
				if _, err := rules.DecodeRulesConfig(data); err == nil {
					t.Errorf("%s rule %s loaded invalid action %#v", filepath.Base(file), rule.ID, action)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no bundled posture rules")
	}
}
