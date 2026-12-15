package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oar"
)

func TestReviewFactsValidationAndSync(t *testing.T) {
	t.Parallel()
	moduleRoot, _, err := resolvePaths(filepath.Clean(filepath.Join("..", "..")))
	if err != nil {
		t.Fatalf("resolvePaths: %v", err)
	}

	if _, err := collectReviewFactEntries(&oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "other.field", Type: "string", ReviewDetail: "field"},
		},
	}); err == nil || !strings.Contains(err.Error(), "outside the host namespace") {
		t.Fatalf("collectReviewFactEntries outside namespace = %v, want namespace error", err)
	}

	if _, err := collectReviewFactEntries(&oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "testhost.flag", Type: "bool", ReviewDetail: "flag"},
		},
	}); err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("collectReviewFactEntries unsupported type = %v, want unsupported type error", err)
	}

	if _, err := generateReviewDetailsDeclaredSource([]reviewFactEntry{
		{published: "testhost.flag", oarType: "oarcore.TypeBool"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported oarType") {
		t.Fatalf("generateReviewDetailsDeclaredSource unsupported oarType = %v, want error", err)
	}

	if err := syncReviewFacts(t.TempDir(), true); err == nil {
		t.Fatal("syncReviewFacts on empty root succeeded, want missing profile error")
	}

	tmpRoot := copyOARProfileToTempRoot(t, moduleRoot)
	for _, rel := range []string{
		filepath.Join("internal", "workflow", "review", "reviewdetails"),
		filepath.Join("internal", "workflow", "review"),
		filepath.Join("internal", "oar"),
	} {
		if err := os.MkdirAll(filepath.Join(tmpRoot, rel), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
	}
	if err := syncReviewFacts(tmpRoot, false); err != nil {
		t.Fatalf("syncReviewFacts write: %v", err)
	}
	if err := syncReviewFacts(tmpRoot, true); err != nil {
		t.Fatalf("syncReviewFacts check fresh: %v", err)
	}
	stalePath := filepath.Join(tmpRoot, "internal", "workflow", "review", "facts.generated.go")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale review facts: %v", err)
	}
	if err := syncReviewFacts(tmpRoot, true); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("syncReviewFacts stale check = %v, want stale error", err)
	}
}

func copyOARProfileToTempRoot(t *testing.T, moduleRoot string) string {
	t.Helper()
	tmpRoot := t.TempDir()
	profileRel := filepath.Join("config", filepath.FromSlash(config.OARProfile.String()))
	raw, err := os.ReadFile(filepath.Join(moduleRoot, profileRel)) // #nosec G304 -- bundled profile under moduleRoot
	if err != nil {
		t.Fatalf("read bundled OAR profile: %v", err)
	}
	dst := filepath.Join(tmpRoot, profileRel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatalf("mkdir temp profile dir: %v", err)
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatalf("write temp OAR profile: %v", err)
	}
	return tmpRoot
}
