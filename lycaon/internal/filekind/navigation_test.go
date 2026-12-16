package filekind

import "testing"

func TestLanguageFamilyAndDialects(t *testing.T) {
	if !IsNavigationSupported("tsx") {
		t.Fatal("expected tsx dialect to participate in source navigation")
	}
	for _, lang := range SupportedLanguages() {
		if !IsNavigationSupported(lang) {
			t.Fatalf("supported language %q not navigation-supported", lang)
		}
	}
	if IsNavigationSupported("markdown") {
		t.Fatal("markdown must stay separate from supported-language inventory")
	}
	if IsCallableLanguage("markdown") {
		t.Fatal("markdown must not be registered as a callable language")
	}

	if LanguageFamily("javascript") != LanguageFamily("typescript") || LanguageFamily("typescript") != LanguageFamily("tsx") {
		t.Fatalf("expected JS/TS/TSX to share one language family: js=%q ts=%q tsx=%q",
			LanguageFamily("javascript"), LanguageFamily("typescript"), LanguageFamily("tsx"))
	}
	if LanguageFamily("c") != LanguageFamily("cpp") {
		t.Fatalf("expected C/C++ to share one language family: c=%q cpp=%q", LanguageFamily("c"), LanguageFamily("cpp"))
	}
	if LanguageFamily("go") == LanguageFamily("python") {
		t.Fatal("go and python must not share a language family")
	}
	if LanguageFamily("java") == LanguageFamily("kotlin") {
		t.Fatal("java and kotlin default to separate families unless explicitly grouped")
	}
}

func TestIdentifierNormalizationAndMatching(t *testing.T) {
	if !SameIdentifier("typescript", "render", "tsx", "render") {
		t.Fatal("expected ts and tsx same-name identifiers to match")
	}
	if SameIdentifier("go", "run", "python", "run") {
		t.Fatal("same-name identifiers across different families must not match")
	}
	if !SameIdentifier("php", "DoWork", "php", "dowork") {
		t.Fatal("php identifiers must match case-insensitively")
	}
	if !SameIdentifier("powershell", "Invoke-Run", "powershell", "invoke-run") {
		t.Fatal("powershell identifiers must match case-insensitively")
	}
	if SameIdentifier("go", "Run", "go", "run") {
		t.Fatal("go identifiers must stay case-sensitive")
	}
	if got := NormalizeIdentifier("c_sharp", "@event"); got != "event" {
		t.Fatalf("c_sharp verbatim normalize = %q, want event", got)
	}
	if got := NormalizeIdentifier("kotlin", "`my func`"); got != "my func" {
		t.Fatalf("kotlin backtick normalize = %q, want 'my func'", got)
	}
	if got := NormalizeIdentifier("json", `"host"`); got != "host" {
		t.Fatalf("json quoted key normalize = %q, want host", got)
	}
}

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
}
