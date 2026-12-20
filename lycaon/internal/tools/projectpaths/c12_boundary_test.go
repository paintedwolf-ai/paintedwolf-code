package projectpaths

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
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
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "r1", Path: projectDir, IsPrimary: true}},
		},
		Host: tools.InvocationHost{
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

func TestReadSessionStatLstatHeldAuthorityClosedExternalAndRebind(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	rootDir := filepath.Join(parent, "root")
	movedDir := filepath.Join(parent, "root-moved")
	decoyDir := filepath.Join(parent, "decoy")
	externalDir := t.TempDir()

	testutil.FailErr(t, "mkdir root", os.MkdirAll(rootDir, 0o755))
	testutil.FailErr(t, "mkdir decoy", os.MkdirAll(decoyDir, 0o755))
	testutil.FailErr(t, "write orig file", os.WriteFile(filepath.Join(rootDir, "orig.txt"), []byte("original"), 0o600))
	testutil.FailErr(t, "write decoy file", os.WriteFile(filepath.Join(decoyDir, "decoy.txt"), []byte("decoy-secret"), 0o600))
	extFile := filepath.Join(externalDir, "granted.txt")
	testutil.FailErr(t, "write external file", os.WriteFile(extFile, []byte("granted"), 0o600))

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "r1", Path: rootDir, IsPrimary: true}},
		},
		Host: tools.InvocationHost{
			SessionScratchDir: externalDir,
		},
	}

	session := NewReadSession(boundary, tctx)

	// 1. Hold original root directory descriptor via initial Resolve + Stat.
	origResolved, err := session.Resolve(t.Context(), "orig.txt")
	testutil.FailErr(t, "resolve orig.txt", err)
	st, err := session.Stat(origResolved)
	testutil.FailErr(t, "stat orig.txt", err)
	if !st.Mode.IsRegular() || st.Size != int64(len("original")) {
		t.Fatalf("orig.txt stat = %+v, want regular size %d", st, len("original"))
	}

	// 2. Explicit external grant (SessionScratchDir) resolves and stats via held external root.
	extResolved, err := session.Resolve(t.Context(), extFile)
	testutil.FailErr(t, "resolve external granted file", err)
	extStat, err := session.Stat(extResolved)
	testutil.FailErr(t, "stat external granted file", err)
	if !extStat.Mode.IsRegular() || extStat.Size != int64(len("granted")) {
		t.Fatalf("external granted stat = %+v, want regular size %d", extStat, len("granted"))
	}

	// 3. Rebind rootDir path on disk to decoyDir; session.Stat/Lstat must stay pinned to original held descriptor.
	testutil.FailErr(t, "rename root aside", os.Rename(rootDir, movedDir))
	testutil.FailErr(t, "rebind root path to decoy", os.Rename(decoyDir, rootDir))

	// Original file is still visible via the held descriptor; decoy.txt at the rebound path is NOT visible.
	pinnedStat, err := session.Stat(origResolved)
	testutil.FailErr(t, "stat orig.txt after rebind", err)
	if pinnedStat.Size != int64(len("original")) {
		t.Fatalf("pinned orig.txt size = %d, want %d", pinnedStat.Size, len("original"))
	}
	decoyResolved := origResolved
	decoyResolved.Abs = filepath.Join(rootDir, "decoy.txt")
	decoyResolved.ScopeRel = "decoy.txt"
	if _, err := session.Stat(decoyResolved); err == nil {
		t.Fatal("session.Stat consulted rebound decoy directory instead of held root descriptor")
	}
	if _, err := session.Lstat(decoyResolved); err == nil {
		t.Fatal("session.Lstat consulted rebound decoy directory instead of held root descriptor")
	}

	// 4. Closed session semantics: after Close(), Stat and Lstat return os.ErrClosed.
	session.Close()
	if _, err := session.Stat(origResolved); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Stat after Close = %v, want os.ErrClosed", err)
	}
	if _, err := session.Lstat(origResolved); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Lstat after Close = %v, want os.ErrClosed", err)
	}
}
