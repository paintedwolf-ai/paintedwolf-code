package workflowadmin_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestListBlueprintsAPINeverLeaksOutsideSentinel(t *testing.T) {
	f := newRoutesFixture(t, nil)
	outsideDir := t.TempDir()
	sentinelPath := filepath.Join(outsideDir, "secret.md")
	sentinelBody := "---\ntitle: OUTSIDE_SECRET_TITLE\nstatus: approved\n---\n\nOUTSIDE_SECRET_BODY\n"
	testutil.FailErr(t, "write outside sentinel", os.WriteFile(sentinelPath, []byte(sentinelBody), 0o600))

	nestedRel := blueprint.ConventionPath("nested/valid.md")
	valid, err := f.blueprints.Create(t.Context(), f.project.ID, "Valid Nested Plan", nestedRel, "", "# Valid\n")
	testutil.FailErr(t, "create valid blueprint", err)

	escapeRel := blueprint.ConventionPath("escape.md")
	escapeAbs := filepath.Join(f.workDir, filepath.FromSlash(escapeRel))
	testutil.FailErr(t, "create escaping symlink", os.Symlink(sentinelPath, escapeAbs))

	rec := f.do(t, http.MethodGet, "/v1/projects/"+f.project.ID+"/blueprints", "", "")
	if strings.Contains(rec.Body.String(), "OUTSIDE_SECRET") {
		t.Fatalf("sentinel content leaked in HTTP response: %s", rec.Body.String())
	}
	list := decodeOK[wire.BlueprintListResponse](t, rec, http.StatusOK)
	if len(list.Blueprints) != 1 {
		t.Fatalf("blueprints = %+v, want 1 valid entry", list.Blueprints)
	}
	if list.Blueprints[0].ID != valid.ID || list.Blueprints[0].Path != nestedRel || list.Blueprints[0].Title != "Valid Nested Plan" {
		t.Fatalf("valid blueprint metadata changed: %+v", list.Blueprints[0])
	}

	gotSentinel, err := os.ReadFile(sentinelPath)
	testutil.FailErr(t, "read sentinel", err)
	if string(gotSentinel) != sentinelBody {
		t.Fatalf("sentinel modified: %q", gotSentinel)
	}
}
