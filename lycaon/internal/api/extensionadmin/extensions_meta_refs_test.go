package extensionadmin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubProjectsRegistry struct {
	project.Registry
	projects []project.Project
}

func (s *stubProjectsRegistry) List(context.Context) ([]project.Project, error) {
	return append([]project.Project(nil), s.projects...), nil
}

func TestExtensionsCatalogRefreshesReferencedByCountOnCacheHit(t *testing.T) {
	t.Parallel()

	projDir := t.TempDir()
	registry := &stubProjectsRegistry{
		projects: []project.Project{
			{
				ID: "p1",
				Roots: []project.Root{
					{ID: "r1", Path: projDir, Label: "main", IsPrimary: true},
				},
			},
		},
	}
	cat := &Catalog{
		Mutations: &Mutations{},
		Projects:  registry,
	}
	cat.extensionsOverview.put("", wire.ExtensionsCatalogView{
		OK: true,
		Packs: []wire.ExtensionPackSummary{
			{ID: "org/demo", ReferencedBy: 0},
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/api/extensions", nil)
	first, err := cat.buildExtensionsCatalogView(req)
	if err != nil {
		t.Fatalf("first buildExtensionsCatalogView: %v", err)
	}
	if first.Packs[0].ReferencedBy != 0 {
		t.Fatalf("initial ReferencedBy = %d, want 0", first.Packs[0].ReferencedBy)
	}

	// Add a project suggestion file without invalidating the overview cache.
	desiredPath := extpacks.ProjectDesiredPath(projDir)
	if err := os.MkdirAll(filepath.Dir(desiredPath), 0o755); err != nil {
		t.Fatalf("mkdir desired dir: %v", err)
	}
	encoded, err := extpacks.EncodeSuggestion(extpacks.SuggestionManifest{
		Suggest: []extpacks.SuggestedPack{
			{ID: "org/demo", Source: "registry", Version: "1.0.0"},
		},
	})
	if err != nil {
		t.Fatalf("EncodeSuggestion: %v", err)
	}
	if err := os.WriteFile(desiredPath, encoded, 0o600); err != nil {
		t.Fatalf("write suggestion file: %v", err)
	}

	second, err := cat.buildExtensionsCatalogView(req)
	if err != nil {
		t.Fatalf("second buildExtensionsCatalogView: %v", err)
	}
	if second.Packs[0].ReferencedBy != 1 {
		t.Fatalf("cached ReferencedBy after project suggestion added = %d, want 1", second.Packs[0].ReferencedBy)
	}

	// Removing the project suggestion must immediately drop ReferencedBy back to 0.
	if err := os.Remove(desiredPath); err != nil {
		t.Fatalf("remove suggestion file: %v", err)
	}
	third, err := cat.buildExtensionsCatalogView(req)
	if err != nil {
		t.Fatalf("third buildExtensionsCatalogView: %v", err)
	}
	if third.Packs[0].ReferencedBy != 0 {
		t.Fatalf("cached ReferencedBy after project suggestion removed = %d, want 0", third.Packs[0].ReferencedBy)
	}
}
