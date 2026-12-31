package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
)

func TestVendorPins(t *testing.T) {
	const (
		scanners = "lycaon/config/runtime/scanners/"
		ledger   = scanners + "rules-provenance.yaml"
		secret   = "lycaon/config/packs/painted-wolf/security/host/secret-mint/zxcvbn-provenance.yaml"
		tree     = scanners + "rules/vendor/demo/"
		license  = tree + "LICENSE"
		ruleFile = tree + "rule.yaml"
	)
	pin := "vendors:\n  - id: demo\n    upstream: https://example.org/demo\n    include: [rules]\n" +
		"    commit: " + strings.Repeat("a", 40) + "\n    tree_sha256: " + strings.Repeat("b", 64) + "\n"
	scanner := pin + "    paths: [vendor/demo]\n"
	for _, tc := range []struct {
		name, file string
		line       int
		key        string
		tree       func(control bool) map[string]string
	}{
		{"scan-rule-vendors-are-pinned", ledger, 2, "demo", func(control bool) map[string]string {
			data := scanner
			if !control {
				data = strings.Replace(data, strings.Repeat("a", 40), "main", 1)
			}
			return map[string]string{ledger: data}
		}},
		{"scan-rule-patches-are-pinned", ledger, 2, "demo", func(control bool) map[string]string {
			data := scanner
			if !control {
				data += "    patch_sha256: " + strings.Repeat("c", 64) + "\n"
			}
			return map[string]string{ledger: data}
		}},
		{"scan-rule-vendors-carry-rule-files", ledger, 2, "demo:vendor/demo", func(control bool) map[string]string {
			files := map[string]string{ledger: scanner, license: "MIT"}
			if control {
				files[ruleFile] = "rules: [{id: demo}]"
			}
			return files
		}},
		{"scan-rule-trees-hold-only-regular-files", tree + ".git", 0, "git", func(control bool) map[string]string {
			files := map[string]string{license: "MIT"}
			if !control {
				files[tree+".git"] = "gitdir: elsewhere"
			}
			return files
		}},
		{"scan-rule-files-are-tracked", ruleFile, 0, "untracked", func(bool) map[string]string {
			return map[string]string{license: "MIT", ruleFile: "rules: []"}
		}},
		{"zxcvbn-passwords-are-pinned", secret, 2, "demo", func(control bool) map[string]string {
			data := pin
			if !control {
				data = strings.Replace(data, "https:", "http:", 1)
			}
			return map[string]string{secret: data}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := invariantstest.Rule(t, vendorpin.Family, tc.name)
			for _, want := range []invariantstest.Outcome{invariantstest.Violates, invariantstest.Passes} {
				control := want == invariantstest.Passes
				files := tc.tree(control)
				if files[ledger] != "" {
					files["lycaon/internal/testutil/scantest/provenance.go"] = "package scantest\nfunc LoadRulesProvenance() {}"
				}
				if files[secret] != "" {
					files["lycaon/config/paths.go"] = "package config\nconst SecretMintProvenance = \"zxcvbn-provenance.yaml\""
				}
				c := invariantstest.Fixture(t, files)
				if tc.key == "untracked" {
					gittest.Init(t, c.Root())
					gittest.Run(t, c.Root(), "add", license)
					if control {
						gittest.Run(t, c.Root(), "add", ruleFile)
					}
				}
				res := invariants.Evaluate(c, rule)
				invariantstest.Expect(t, res, want, 1)
				if !control {
					invariantstest.ExpectSite(t, res.Violations, tc.file, tc.line, 0, invariants.ID{Call: "check", Finding: "violation", Key: tc.key})
				}
			}
		})
	}
}
