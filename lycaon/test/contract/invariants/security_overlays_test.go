package invariants_test

import (
	"slices"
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
type policy struct { read, write []string }
func stock() policy { return policy{read: []string{cfg.Rules}} }
func tighten(base, extra policy) policy {
	return policy{read: merge.Union(base.read, extra.read), write: merge.Union(base.write, extra.write)}
}
func effective(extra policy) policy {
	base := stock()
	return tighten(base, extra)
}
func rules(extra []string) []string { return merge.AddNew(cfg.Rules, nil, extra) }
`,
	}
	rule := invariantstest.Rule(t, failclosed.Family, "security-overlays-only-tighten")
	rule.Exempt = []invariants.Exemption{{Key: reviewed, Reason: "device preferences"}}
	corpus := invariantstest.Fixture(t, tree)
	invariantstest.Expect(t, invariants.Evaluate(corpus, rule), invariantstest.Passes, 0)
	unreviewed := invariants.Evaluate(corpus, invariantstest.Bare(rule))
	invariantstest.Expect(t, unreviewed, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, unreviewed.Violations, reader, 7, reviewed)
	stale := rule
	stale.Exempt = append(slices.Clone(rule.Exempt), invariants.Exemption{Key: reader + ":removed:Defaults", Reason: "deleted reader"})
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
func changedField() policy { return policy{read: []string{cfg.Rules}} }
func overwrite(extra policy) policy {
	base := changedField()
	base.read = nil
	return tighten(base, extra)
}
func partialReader() policy { return policy{write: []string{cfg.Rules}} }
func partial(base, extra policy) policy {
	return policy{read: merge.Union(base.read, extra.read), write: extra.write}
}
func relax(extra policy) policy {
	base := partialReader()
	return partial(base, extra)
}
func wrongReader() policy { return policy{write: []string{cfg.Rules}} }
func wrongField(base, extra policy) policy {
	return policy{read: merge.Union(base.read, extra.read), write: merge.Union(base.read, extra.write)}
}
func misroute(extra policy) policy {
	base := wrongReader()
	return wrongField(base, extra)
}
`
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tree), rule), invariantstest.Violates, 7)
}
