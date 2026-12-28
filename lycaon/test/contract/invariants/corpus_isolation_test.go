package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

func TestCatalogAndMirrorRulesReadFixtureCorpusIndependentlyOfStock(t *testing.T) {
	t.Parallel()

	t.Run("client notices read fixture yaml", func(t *testing.T) {
		t.Parallel()
		rule := invariantstest.Rule(t, specsync.Family, "generated-client-notices-match-the-catalog")
		const noticeYAML = "title: Sample\nmessage: Sample message\nscope: app\n"
		const matchingTS = "export const CLIENT_NOTICES = {\n  fixture_only: { title: \"Sample\" },\n};\n"
		const driftedTS = "export const CLIENT_NOTICES = {\n  other_notice: { title: \"Other\" },\n};\n"
		base := func(ts string) map[string]string {
			return map[string]string{
				"lycaon/config/packs/painted-wolf/platform/host/client-notices/fixture_only.yaml": noticeYAML,
				"lycaon-den/src/notices/client-notices.generated.ts":                              ts,
			}
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base(matchingTS)), rule), invariantstest.Passes, 0)
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base(driftedTS)), rule), invariantstest.Violates, 2)
	})

	t.Run("web research catalog reads fixture yaml and checks default_enabled both ways", func(t *testing.T) {
		t.Parallel()
		rule := invariantstest.Rule(t, specsync.Family, "web-research-catalog-matches-den")
		const yamlCatalog = `providers:
  - id: mwmbl
    kind: keyless
    label: Mwmbl
    default_endpoint: https://mwmbl.org
    test_query: test
    hint: opt-in keyless
  - id: hn
    kind: keyless
    label: Hacker News
    default_endpoint: https://hn.algolia.com
    roles: [results, seeds]
    default_enabled: true
    test_query: test
    hint: bundled keyless
`
		const matchingTS = `export const WEB_RESEARCH_CATALOG = [
  { id: "mwmbl", roles: ["results"] },
  { id: "hn", roles: ["results", "seeds"], default_enabled: true },
] as const;
`
		const spuriousDefaultEnabledTS = `export const WEB_RESEARCH_CATALOG = [
  { id: "mwmbl", roles: ["results"], default_enabled: true },
  { id: "hn", roles: ["results", "seeds"], default_enabled: true },
] as const;
`
		base := func(ts string) map[string]string {
			return map[string]string{
				"lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml": yamlCatalog,
				"lycaon-den/src/settings/web-research-catalog.generated.ts":                      ts,
			}
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base(matchingTS)), rule), invariantstest.Passes, 0)
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, base(spuriousDefaultEnabledTS)), rule), invariantstest.Violates, 1)
	})

	t.Run("scan pack enum checks effective scan.CategoryAll constant", func(t *testing.T) {
		t.Parallel()
		rule := invariantstest.Rule(t, catalogload.Family, "scan-tool-catalog-enums-match-the-wire")
		files := func(allVal string) map[string]string {
			return map[string]string{
				"lycaon/pkg/api/scan.go": `package api
type ScanCategory string
const ScanCategorySecurity ScanCategory = "security"
func AllScanCategoryValues() []ScanCategory { return []ScanCategory{ScanCategorySecurity} }
type FindingLevel string
const FindingLevelHigh FindingLevel = "high"
func AllFindingLevelValues() []FindingLevel { return []FindingLevel{FindingLevelHigh} }
`,
				"lycaon/internal/scan/categories.go": "package scan\nconst CategoryAll = " + `"` + allVal + `"` + "\n",
				"lycaon/config/packs/painted-wolf/platform/tools/schemas/scan_pack.yaml": `description: scan
schema:
  properties:
    categories:
      items:
        enum: [all, security]
`,
				"lycaon/config/packs/painted-wolf/platform/tools/schemas/scan_query.yaml": `description: query
schema:
  properties:
    level:
      enum: [high]
`,
			}
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files("all")), rule), invariantstest.Passes, 0)
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files("everything")), rule), invariantstest.Violates, 2)
	})
}
