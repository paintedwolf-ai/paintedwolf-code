package hostresources

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWeasyPrintRegisteredAsLocalDocumentProcess(t *testing.T) {
	t.Parallel()

	service, err := NewService(t.TempDir())
	testutil.FailErr(t, "load bundled host-resources catalog", err)

	var found *Definition
	for i := range service.defs {
		if service.defs[i].ID == "weasyprint" {
			found = &service.defs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("weasyprint not registered in bundled host-resources catalog")
	}
	if found.Family != "documents" || found.Category != "Documents" {
		t.Fatalf("weasyprint family=%q category=%q, want documents / Documents", found.Family, found.Category)
	}
	if !slices.Contains(found.Surfaces, SurfaceProcessExec) {
		t.Fatalf("weasyprint surfaces=%v, want %q", found.Surfaces, SurfaceProcessExec)
	}
	if len(found.Realizations) != 1 {
		t.Fatalf("weasyprint realizations=%d, want 1", len(found.Realizations))
	}
	r := found.Realizations[0]
	if r.Discover.Executable == nil || !slices.Contains(r.Discover.Executable.Names, "weasyprint") {
		t.Fatalf("weasyprint discover=%#v, want executable weasyprint", r.Discover)
	}
	if len(r.Connections) != 1 || r.Connections[0].Mode != ConnectionNone {
		t.Fatalf("weasyprint connections=%#v, want single mode %q", r.Connections, ConnectionNone)
	}

	groups, err := ParseRequirementGroups("pandoc|weasyprint")
	testutil.FailErr(t, "parse pandoc|weasyprint group", err)
	if len(groups) != 1 || !slices.Equal(groups[0].Alternatives, []string{"pandoc", "weasyprint"}) {
		t.Fatalf("groups=%#v, want single alternative group [pandoc weasyprint]", groups)
	}
}
