package filekind

import "testing"

func TestCallableClassificationCoversSupportedLanguages(t *testing.T) {
	declarative := map[string]bool{
		"dockerfile": true,
		"hcl":        true,
		"html":       true,
		"json":       true,
		"promql":     true,
		"proto":      true,
		"vue":        true,
		"xml":        true,
		"yaml":       true,
	}
	for _, lang := range SupportedLanguages() {
		wantCallable := !declarative[lang]
		if got := IsCallableLanguage(lang); got != wantCallable {
			t.Errorf("IsCallableLanguage(%q) = %v, want %v", lang, got, wantCallable)
		}
	}
	for lang, want := range map[string]bool{"tsx": true, "jsx": true, "markdown": false, "": false} {
		if got := IsCallableLanguage(lang); got != want {
			t.Errorf("IsCallableLanguage(%q) = %v, want %v", lang, got, want)
		}
	}
}
