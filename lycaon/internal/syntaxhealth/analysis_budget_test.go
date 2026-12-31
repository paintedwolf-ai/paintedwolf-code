package syntaxhealth_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// pathologicalBash drives sustained parser recovery.
func pathologicalBash(lines int) []byte {
	var b strings.Builder
	b.WriteString("  log) printf \"%s\\n\" \"x\" ;;\n")
	for i := 0; i < lines; i++ {
		b.WriteString("  local va=\"${arr[@]:-}\"\n")
		b.WriteString("  if [[ -n \"${v}\" ]]; then printf '%s' \"${v}\"; fi\n")
	}
	return []byte(b.String())
}

// An incomplete parse returns StatusIncomplete with timeout evidence.
func TestAnalysisDiagnosticsMakesNoClaimWhenParseExceedsBudget(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.SourceParsing: "version: 1\nvalidation_timeout_ms: 30000\nanalysis_timeout_ms: 1\n"})
	parsed := syntaxhealth.Analyze(t.Context(), "bash", "", pathologicalBash(160), tsparse.Analysis)
	if parsed.Status != syntaxhealth.StatusIncomplete {
		t.Fatalf("status = %q, want %q (failure=%+v)", parsed.Status, syntaxhealth.StatusIncomplete, parsed.Failure)
	}
	if parsed.Failure == nil || parsed.Failure.Reason != "timeout" || parsed.Failure.TimeoutMS != 1 {
		t.Fatalf("failure = %+v, want timeout with TimeoutMS=1", parsed.Failure)
	}
}

func TestAnalysisDiagnosticsStillReportsOnOrdinarySource(t *testing.T) {
	parsed := syntaxhealth.Analyze(t.Context(), "bash", "", []byte("echo hello\nls -la\n"), tsparse.Analysis)
	diags := parsed.Diagnostics
	if parsed.Status != syntaxhealth.StatusClean {
		t.Fatalf("status = %q, want %q", parsed.Status, syntaxhealth.StatusClean)
	}
	if len(diags) != 0 {
		t.Fatalf("clean source reported %d diagnostic(s): %+v", len(diags), diags)
	}
}
