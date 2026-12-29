package toolusage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateSuiteReportRefusesExistingFile(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(outPath, []byte("existing-report"), 0o600); err != nil {
		t.Fatalf("seed report: %v", err)
	}
	err := createSuiteReport(outPath, SuiteReport{Version: 1, SuiteID: "s1"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("createSuiteReport existing err = %v, want already exists", err)
	}
	got, readErr := os.ReadFile(outPath)
	if readErr != nil || string(got) != "existing-report" {
		t.Fatalf("existing report modified: (%q, %v)", got, readErr)
	}
}
