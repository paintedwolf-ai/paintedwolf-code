package extpacks_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Project survey files load without error and are reported as unused.
func TestProjectSurveyFilesAreReported(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	project := t.TempDir()
	reported := func() bool {
		t.Helper()
		catalog, err := extpacks.ResolveCatalog(t.Context(), []string{project}, nil)
		testutil.FailErr(t, "resolve project catalog", err)
		for _, diag := range catalog.Diagnostics {
			if diag.Code == extpacks.DiagRetiredToolNamed && diag.Severity == extpacks.SeverityWarning {
				return true
			}
		}
		return false
	}
	if reported() {
		t.Fatal("a project without survey files is reported")
	}
	folder := filepath.Join(project, settingsoverlay.DirName(), "survey")
	testutil.FailErr(t, "create survey folder", os.MkdirAll(folder, 0o700))
	testutil.FailErr(t, "write survey bundle", os.WriteFile(filepath.Join(folder, "custom.yaml"), []byte("id: custom\n"), 0o600))
	if !reported() {
		t.Fatal("survey files are not reported")
	}
}
