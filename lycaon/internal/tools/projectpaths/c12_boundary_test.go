package projectpaths

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestSameDirectoryBoundary(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	aliasA := filepath.Join(t.TempDir(), "alias-a")
	testutil.FailErr(t, "symlink alias", os.Symlink(dirA, aliasA))

	regFile := filepath.Join(dirA, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(regFile, []byte("ok"), 0o600))

	if !sameDirectory(dirA, dirA) {
		t.Fatal("sameDirectory(dirA, dirA) = false, want true")
	}
	if !sameDirectory(dirA, aliasA) {
		t.Fatal("sameDirectory(dirA, aliasA) = false, want true")
	}
	if sameDirectory(dirA, dirB) {
		t.Fatal("sameDirectory(dirA, dirB) = true, want false")
	}
	if sameDirectory(dirA, regFile) {
		t.Fatal("sameDirectory(dirA, regularFile) = true, want false")
	}
	if sameDirectory(dirA, filepath.Join(dirA, "missing")) {
		t.Fatal("sameDirectory(dirA, missing) = true, want false")
	}
	if sameDirectory(dirA, filepath.Join(dirA, "..", filepath.Base(dirB))) {
		t.Fatal("sameDirectory accepted traversal to distinct directory")
	}
}

func TestResolveFilesystemPathAndExistingEffectAnchorBoundary(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	scratchDir := t.TempDir()
	outsideDir := t.TempDir()

	// existingEffectAnchor walks up to the nearest existing ancestor.
	nestedMissing := filepath.Join(scratchDir, "a", "b", "c.txt")
	if got := existingEffectAnchor(nestedMissing); got != scratchDir {
		t.Fatalf("existingEffectAnchor(%q) = %q, want %q", nestedMissing, got, scratchDir)
	}
	if got := existingEffectAnchor(scratchDir); got != scratchDir {
		t.Fatalf("existingEffectAnchor(%q) = %q, want %q", scratchDir, got, scratchDir)
	}

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, profiles)
	tctx := tools.ToolContext{
		Source: tools.SourceAccess{
			ProjectDir: projectDir,
			Roots:      []projectroot.RootRef{{ID: "r1", Path: projectDir, Primary: true}},
		},
		Host: tools.HostEnvironment{
			SessionScratchDir: scratchDir,
		},
	}

	// Positive control: path inside approved session scratch directory resolves cleanly.
	inScratch := filepath.Join(scratchDir, "nested", "out.txt")
	resolved, ok, err := resolveFilesystemPath(t.Context(), boundary, tctx, inScratch, sandbox.PathOpWrite)
	testutil.FailErr(t, "resolve inside scratch", err)
	if !ok || !resolved.External {
		t.Fatalf("expected external resolution inside scratch, got ok=%v resolved=%+v", ok, resolved)
	}

	// Negative 1: ungranted outside path is refused.
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("secret"), 0o600))
	if _, ok, err := resolveFilesystemPath(t.Context(), boundary, tctx, outsideFile, sandbox.PathOpWrite); err == nil && ok {
		t.Fatal("resolveFilesystemPath admitted ungranted outside path")
	}

	// Negative 2: traversal out of scratch directory is refused.
	traversal := filepath.Join(scratchDir, "..", filepath.Base(outsideDir), "secret.txt")
	if _, ok, err := resolveFilesystemPath(t.Context(), boundary, tctx, traversal, sandbox.PathOpWrite); err == nil && ok {
		t.Fatal("resolveFilesystemPath admitted parent traversal out of scratch")
	}

	// Negative 3: symlink inside scratch pointing outside scratch is refused.
	escapeLink := filepath.Join(scratchDir, "escape.txt")
	testutil.FailErr(t, "symlink escape", os.Symlink(outsideFile, escapeLink))
	if _, ok, err := resolveFilesystemPath(t.Context(), boundary, tctx, escapeLink, sandbox.PathOpWrite); err == nil && ok {
		t.Fatal("resolveFilesystemPath admitted symlink escaping scratch")
	}
}
