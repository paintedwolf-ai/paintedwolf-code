package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/densource"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestDenInputs(t *testing.T) {
	const nav = "lycaon-den/src/settings/settings-nav-model.ts"
	const model = `label: "General"
label: "Advanced"
label: "Approvals"
label: "Models"
label: "Security"
label: "Tools"
label: "Projects"
label: "Providers"
label: "Notifications"
label: "Secrets"
export const GENERAL_SETTINGS_TABS: NavList = [
  { id: "display", label: "Display" },
];
`
	for _, tc := range []struct {
		rule, file, key string
		line            int
		input, bad, fix string
	}{
		{
			"den-names-no-closeout-surface", "lycaon-den/src/progress.ts", "observe_synthesis", 2,
			"// Progress\nexport const hidden = id === 'observe_synthesis'\n",
			"observe_synthesis", "observe_plan",
		},
		{
			"settings-pointers-name-real-sections", "docs/settings.md", "General → Colour", 2,
			"Preferences\nSettings → General → Colour.\n", "Colour", "Display",
		},
		{
			"settings-pointers-name-real-sections", "docs/settings.md", "Approvals → Saved", 1,
			"Settings → Approvals → Saved.\n", "Saved", "When we ask",
		},
		{
			"settings-pointers-name-real-sections", "lycaon/config/packs/help.yaml", "Settings → Generalized", 1,
			"help: Settings → Generalized.\n", "Generalized", "General",
		},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rule := invariantstest.Rule(t, densource.Family, tc.rule)
			files := map[string]string{
				nav:                                      model,
				hostConfig + "coordinator-surfaces.yaml": "observe_synthesis: {exit: report}\nobserve_plan: {exit: plan}\n",
				"lycaon-den/src/settings/security/approvals-settings-copy.ts": "  tabAsk: \"When we ask\",\n",
				"docs/settings.md":              "Preferences",
				"lycaon/config/packs/help.yaml": "help: Preferences",
			}
			files[tc.file] = tc.input
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, 0, invariants.ID{Call: "check", Finding: "violation", Key: tc.key})
			files[tc.file] = strings.Replace(tc.input, tc.bad, tc.fix, 1)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
		})
	}
}
