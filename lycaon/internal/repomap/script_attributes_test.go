package repomap

import "testing"

func TestScriptAttributesSelectTheLanguage(t *testing.T) {
	for _, tc := range []struct {
		label      string
		attributes []string
		language   string
	}{
		{"default", []string{"setup"}, "javascript"},
		{"spaced", []string{"setup", `lang = "ts"`}, "typescript"},
		{"unquoted", []string{"lang=ts", "setup"}, "typescript"},
		{"tsx", []string{`lang='tsx'`}, "tsx"},
		{"data", []string{`data-lang="ts"`}, "javascript"},
		{"value", []string{`title='lang="ts"'`}, "javascript"},
		{"module", []string{"type=module"}, "javascript"},
		{"dynamic", []string{`:lang="value"`}, ""},
		{"unknown", []string{`lang='coffee'`}, ""},
		{"data-only", []string{`type="application/ld+json"`}, ""},
		{"conflicting", []string{`type="text/javascript"`, `lang="ts"`}, ""},
		{"repeated", []string{`lang="ts"`, `lang="js"`}, ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var a ScriptAttributes
			for _, attribute := range tc.attributes {
				a.Add(attribute)
			}
			if got := a.Language("javascript"); got != tc.language {
				t.Fatalf("language %q, want %q", got, tc.language)
			}
		})
	}
}

func TestScriptSetupRequiresExactAttribute(t *testing.T) {
	var a ScriptAttributes
	a.Add("data-setup")
	a.Add(`title="setup"`)
	if a.Setup() {
		t.Fatal("accepted lookalike setup")
	}
	a.Add("setup")
	if !a.Setup() {
		t.Fatal("lost setup flag")
	}
}
