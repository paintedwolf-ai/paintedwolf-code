package graph

import "testing"

func TestEveryLanguageWithFunctionsSaysWhatItsHeadersSee(t *testing.T) {
	for lang, d := range providers {
		if _, declared := scopings[lang]; declared != (d.scope != structural) {
			t.Errorf("%s: scoping declared = %t, functions = %t", lang, declared, d.scope != structural)
		}
	}
	for lang := range scopings {
		if _, known := providers[lang]; !known {
			t.Errorf("%s has a scoping and no provider", lang)
		}
	}
}
