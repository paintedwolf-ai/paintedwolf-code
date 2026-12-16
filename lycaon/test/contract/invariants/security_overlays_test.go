package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestSecurityOverlayOwnership(t *testing.T) {
	const reader = "internal/policy/reader.go"
	const reviewed = reader + ":preferences:Defaults"
	tree := map[string]string{
		"lycaon/config/paths.go": `package config
const SecurityHost = "security"
const Defaults = SecurityHost + "/defaults"
const Limits = SecurityHost + "/limits"
const Rules = SecurityHost + "/rules"
`,
		"lycaon/internal/securityoverlay/merge.go": `package securityoverlay
func Union(base, extra []string) []string { return append(base, extra...) }
func AddNew(catalog string, base, extra []string) []string { return append(base, extra...) }
`,
		"lycaon/" + reader: `package policy
import (
	"os"
	cfg "github.com/lycaon/lycaon/config"
	merge "github.com/lycaon/lycaon/internal/securityoverlay"
)
func preferences() string { return cfg.Defaults }
func limits() []string { return []string{cfg.Limits} }
func combine(base, extra []string) []string { return merge.Union(base, extra) }
func load(path string) []string {
	base := limits()
	raw, _ := os.ReadFile(path)
	return combine(base, []string{string(raw)})
}
func rules(extra []string) []string { return merge.AddNew(cfg.Rules, nil, extra) }
`,
	}
	rule := invariantstest.Rule(t, failclosed.Family, "security-overlays-only-tighten")
	rule.Exempt = []invariants.Exemption{{Key: reviewed, Reason: "device preferences"}}
	corpus := invariantstest.Fixture(t, tree)
	invariantstest.Expect(t, invariants.Evaluate(corpus, rule), invariantstest.Passes, 0)
	invariantstest.Expect(t, invariants.Evaluate(corpus, invariantstest.Bare(rule)), invariantstest.Violates, 1)
	stale := rule
	stale.Exempt = append(rule.Exempt, invariants.Exemption{Key: reader + ":removed:Defaults", Reason: "deleted reader"})
	invariantstest.Expect(t, invariants.Evaluate(corpus, stale), invariantstest.StaleExemption, 0)

	tree["lycaon/"+reader] = strings.Replace(tree["lycaon/"+reader], "return cfg.Defaults", "return cfg.Defaults + cfg.Limits", 1) + `
func secondReader() string { return cfg.Defaults }
func bypass() string {
	_ = merge.AddNew(cfg.Rules, nil, nil)
	return cfg.Limits
}
func overwritten() []string { return []string{cfg.Rules} }
func replace(extra []string) []string {
	base := overwritten()
	base = nil
	return combine(base, extra)
}
`
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tree), rule), invariantstest.Violates, 4)
}
