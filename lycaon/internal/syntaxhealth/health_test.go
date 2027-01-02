package syntaxhealth

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestEverySupportedLanguageHasExplicitParseState(t *testing.T) {
	for _, language := range filekind.SupportedLanguages() {
		t.Run(language, func(t *testing.T) {
			report := Analyze(context.Background(), language, "", nil, tsparse.Validation)
			if report.Status == StatusUnsupported {
				t.Fatalf("supported language %q resolved as unsupported", language)
			}
			if report.Language != language {
				t.Fatalf("language = %q want %q", report.Language, language)
			}
		})
	}
}

func TestAnalyzeJSONAcceptsPositiveScientificExponent(t *testing.T) {
	clean := Analyze(context.Background(), "", "settings.json", []byte("{\"eps\":1E+8}\n"), tsparse.Validation)
	if clean.Language != "json" || clean.Status != StatusClean {
		t.Fatalf("valid JSON with positive exponent = %+v, want clean json", clean)
	}
	broken := Analyze(context.Background(), "", "settings.json", []byte("{\"eps\":1E+}\n"), tsparse.Validation)
	if broken.Language != "json" || broken.Status != StatusBroken {
		t.Fatalf("invalid JSON with incomplete exponent = %+v, want broken json", broken)
	}
}
