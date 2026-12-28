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
		const matchingTS = `export type WebResearchProviderId = "mwmbl" | "hn";
export const WEB_RESEARCH_CATALOG = [
  { id: "mwmbl", roles: ["results"] },
  { id: "hn", roles: ["results", "seeds"], default_enabled: true },
] as const;
`
		const spuriousDefaultEnabledTS = `export type WebResearchProviderId = "mwmbl" | "hn";
export const WEB_RESEARCH_CATALOG = [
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

	t.Run("web-research union, defaults, duplicates, and nonliteral inputs are rejected with located sites", func(t *testing.T) {
		t.Parallel()
		const yamlPath = "lycaon/config/packs/painted-wolf/web-research/host/web-research-providers.yaml"
		const tsPath = "lycaon-den/src/settings/web-research-catalog.generated.ts"
		const validYAML = `providers:
  - id: alpha
    kind: keyless
    label: Alpha
    default_endpoint: https://alpha.example
    hint: Alpha search
    test_query: test
    roles: [results]
`
		const enabledYAML = validYAML + "    default_enabled: true\n"
		const validRow = `{ id: "alpha", roles: ["results"] }`
		const enabledRow = `{ id: "alpha", roles: ["results"], default_enabled: true }`
		render := func(union, rows string) string {
			return "export type WebResearchProviderId = " + union + ";\nexport const WEB_RESEARCH_CATALOG = [" + rows + "] as const;\n"
		}
		rule := invariantstest.Bare(invariantstest.Rule(t, specsync.Family, "web-research-catalog-matches-den"))

		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: validYAML,
			tsPath:   render(`"alpha"`, validRow),
		}), rule), invariantstest.Passes, 0)

		extraUnion := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: validYAML,
			tsPath:   render(`"alpha" | "ghost"`, validRow),
		}), rule)
		invariantstest.Expect(t, extraUnion, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, extraUnion.Violations, tsPath, 1, 0, invariants.ID{Call: "web_research_provider_union", Finding: "only_in_registered", Key: "ghost"})

		extraDefault := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: validYAML,
			tsPath:   render(`"alpha"`, enabledRow),
		}), rule)
		invariantstest.Expect(t, extraDefault, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, extraDefault.Violations, tsPath, 2, 0, invariants.ID{Call: "web_research_defaults_web_research_catalog", Finding: "only_in_registered", Key: "alpha"})

		missingDefault := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: enabledYAML,
			tsPath:   render(`"alpha"`, validRow),
		}), rule)
		invariantstest.Expect(t, missingDefault, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, missingDefault.Violations, yamlPath, 9, 0, invariants.ID{Call: "web_research_defaults_web_research_catalog", Finding: "only_in_declared", Key: "alpha"})

		duplicateRow := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: validYAML,
			tsPath:   render(`"alpha"`, validRow+", "+validRow),
		}), rule)
		invariantstest.Expect(t, duplicateRow, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, duplicateRow.Violations, tsPath, 2, 0, invariants.ID{Call: "web_research_providers_web_research_catalog", Finding: "duplicate_in_registered", Key: "alpha"})

		nonliteralDefault := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: validYAML,
			tsPath:   render(`"alpha"`, `{ id: "alpha", roles: ["results"], default_enabled: enabledFlag }`),
		}), rule)
		invariantstest.Expect(t, nonliteralDefault, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, nonliteralDefault.Violations, tsPath, 2, 0, invariants.ID{Call: "check", Finding: "violation", Key: "WEB_RESEARCH_CATALOG:default_enabled"})

		nonliteralUnion := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			yamlPath: validYAML,
			tsPath:   render(`"alpha" | OtherId`, validRow),
		}), rule)
		invariantstest.Expect(t, nonliteralUnion, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, nonliteralUnion.Violations, tsPath, 1, 0, invariants.ID{Call: "check", Finding: "violation", Key: "WebResearchProviderId:nonliteral"})
	})
}
