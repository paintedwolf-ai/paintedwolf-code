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
`
	for _, tc := range []struct {
		rule, file, key string
		line            int
		input, bad, fix string
	}{
		{
			"den-names-no-closeout-surface", "lycaon-den/src/progress.ts", "implement_synthesis", 2,
			"// Progress\nexport const hidden = id === 'implement_synthesis'\n",
			"id === 'implement_synthesis'", "progress.provisional_hidden",
		},
		{
			"settings-pointers-name-real-sections", "docs/settings.md", "General → Colour", 2,
			"Preferences\nSettings → General → Colour.\n", "Colour", "Display",
		},
		{
			"settings-pointers-name-real-sections", "lycaon/config/packs/help.yaml", "Settings → Generalized", 1,
			"help: Settings → Generalized.\n", "Generalized", "General",
		},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rule := invariantstest.Rule(t, densource.Family, tc.rule)
			files := map[string]string{
				nav:                             model,
				"docs/settings.md":              "Preferences",
				"lycaon/config/packs/help.yaml": "help: Preferences",
			}
			files[tc.file] = tc.input
			result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
			invariantstest.Expect(t, result, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, result.Violations, tc.file, tc.line, tc.key)
			files[tc.file] = strings.Replace(tc.input, tc.bad, tc.fix, 1)
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
		})
	}
}
