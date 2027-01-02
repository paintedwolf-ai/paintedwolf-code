package extensionadmin

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubProjectsRegistry struct {
	project.Registry
	projects []project.Project
	listErr  error
}

func (s *stubProjectsRegistry) List(context.Context) ([]project.Project, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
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

func TestExtensionsCatalogFailsWhenProjectReferencesCannotBeRead(t *testing.T) {
	t.Parallel()

	t.Run("project_list_error", func(t *testing.T) {
		t.Parallel()
		listErr := errors.New("project registry unavailable")
		cat := &Catalog{
			Mutations: &Mutations{},
			Projects:  &stubProjectsRegistry{listErr: listErr},
		}
		cat.extensionsOverview.put("", wire.ExtensionsCatalogView{
			OK:    true,
			Packs: []wire.ExtensionPackSummary{{ID: "org/demo"}},
		})
		req := httptest.NewRequest(http.MethodGet, "/api/extensions", nil)
		if _, err := cat.buildExtensionsCatalogView(req); !errors.Is(err, listErr) {
			t.Fatalf("buildExtensionsCatalogView err = %v, want %v", err, listErr)
		}
	})

	t.Run("corrupt_project_suggestion_file_skipped_with_log", func(t *testing.T) {
		t.Parallel()
		badDir := t.TempDir()
		badPath := extpacks.ProjectDesiredPath(badDir)
		if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
			t.Fatalf("mkdir bad desired dir: %v", err)
		}
		if err := os.WriteFile(badPath, []byte(":::not valid yaml::: ["), 0o600); err != nil {
			t.Fatalf("write corrupt suggestion: %v", err)
		}

		goodDir := t.TempDir()
		goodPath := extpacks.ProjectDesiredPath(goodDir)
		if err := os.MkdirAll(filepath.Dir(goodPath), 0o755); err != nil {
			t.Fatalf("mkdir good desired dir: %v", err)
		}
		encoded, err := extpacks.EncodeSuggestion(extpacks.SuggestionManifest{
			Suggest: []extpacks.SuggestedPack{{ID: "org/demo", Source: "registry", Version: "1.0.0"}},
		})
		if err != nil {
			t.Fatalf("EncodeSuggestion: %v", err)
		}
		if err := os.WriteFile(goodPath, encoded, 0o600); err != nil {
			t.Fatalf("write good suggestion: %v", err)
		}

		var logs bytes.Buffer
		cat := &Catalog{
			Mutations: &Mutations{},
			responses: &httpio.Responder{Logger: slog.New(slog.NewTextHandler(&logs, nil))},
			Projects: &stubProjectsRegistry{
				projects: []project.Project{
					{ID: "p-bad", Roots: []project.Root{{ID: "r-bad", Path: badDir, Label: "main", IsPrimary: true}}},
					{ID: "p-good", Roots: []project.Root{{ID: "r-good", Path: goodDir, Label: "main", IsPrimary: true}}},
				},
			},
		}
		cat.extensionsOverview.put("", wire.ExtensionsCatalogView{
			OK:    true,
			Packs: []wire.ExtensionPackSummary{{ID: "org/demo"}},
		})
		req := httptest.NewRequest(http.MethodGet, "/api/extensions", nil)
		view, err := cat.buildExtensionsCatalogView(req)
		if err != nil {
			t.Fatalf("corrupt suggestion in one project should not fail catalog view: %v", err)
		}
		if view.Packs[0].ReferencedBy != 1 {
			t.Fatalf("ReferencedBy = %d, want 1 from readable project", view.Packs[0].ReferencedBy)
		}
		if !strings.Contains(logs.String(), "p-bad") {
			t.Fatalf("expected warning log for skipped project p-bad, got %q", logs.String())
		}
	})
}
