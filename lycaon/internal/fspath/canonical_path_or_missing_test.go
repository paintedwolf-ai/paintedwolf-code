package fspath

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCanonicalPathOrMissingRefusesAnythingButAMissingName(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "filepath.EvalSymlinks failed", err)
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "dangling")); err != nil {
		testutil.FailErr(t, "os.Symlink failed", err)
	}
	if err := os.Symlink(filepath.Join(root, "loop"), filepath.Join(root, "loop")); err != nil {
		testutil.FailErr(t, "os.Symlink failed", err)
	}
	if err := os.Symlink(filepath.Join(root, "pair_b"), filepath.Join(root, "pair_a")); err != nil {
		testutil.FailErr(t, "os.Symlink pair_a failed", err)
	}
	if err := os.Symlink(filepath.Join(root, "pair_a"), filepath.Join(root, "pair_b")); err != nil {
		testutil.FailErr(t, "os.Symlink pair_b failed", err)
	}
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		testutil.FailErr(t, "os.Mkdir failed", err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		testutil.FailErr(t, "os.Chmod failed", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	for name, want := range map[string]string{
		filepath.Join(root, "missing", "sock"):  filepath.Join(root, "missing", "sock"),
		filepath.Join(root, "dangling"):         filepath.Join(root, "gone"),
		filepath.Join(root, "dangling", "sock"): filepath.Join(root, "gone", "sock"),
		file:                                    file,
	} {
		if got, ok := CanonicalPathOrMissing(name); !ok || got != want {
			t.Errorf("CanonicalPathOrMissing(%s) = %q, %v; want %q, true", name, got, ok, want)
		}
		if got := CanonicalPath(name); got != want {
			t.Errorf("CanonicalPath(%s) = %q; want %q", name, got, want)
		}
	}
	for _, missing := range []string{
		filepath.Join(root, "dangling"),
		filepath.Join(root, "dangling", "sock"),
	} {
		if got, ok := CanonicalExistingPath(missing); ok {
			t.Errorf("CanonicalExistingPath(%s) = %q, true; want refused", missing, got)
		}
	}
	loops := []string{
		filepath.Join(root, "loop"),
		filepath.Join(root, "loop", "sock"),
		filepath.Join(root, "pair_a"),
		filepath.Join(root, "pair_a", "sock"),
	}
	for _, name := range loops {
		if got := CanonicalPath(name); got != "" {
			t.Errorf("CanonicalPath(%s) = %q; want empty", name, got)
		}
		if got, ok := CanonicalExistingPath(name); ok {
			t.Errorf("CanonicalExistingPath(%s) = %q, true; want refused", name, got)
		}
	}
	refused := append([]string{filepath.Join(file, "sock")}, loops...)
	if os.Geteuid() != 0 {
		refused = append(refused, filepath.Join(locked, "sock"))
	}
	for _, name := range refused {
		if got, ok := CanonicalPathOrMissing(name); ok {
			t.Errorf("%s resolved to %q, want refused", name, got)
		}
	}
}

func TestCanonicalPathOrMissingResolvesSymlinkBeforeDotDot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "filepath.EvalSymlinks failed", err)
	granted := filepath.Join(root, "granted")
	outsideSub := filepath.Join(root, "outside", "sub")
	testutil.FailErr(t, "mkdir granted", os.MkdirAll(granted, 0o755))
	testutil.FailErr(t, "mkdir outside/sub", os.MkdirAll(outsideSub, 0o755))
	existingSecret := filepath.Join(root, "outside", "secret.txt")
	testutil.FailErr(t, "write secret", os.WriteFile(existingSecret, []byte("s"), 0o600))
	regularFile := filepath.Join(granted, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(regularFile, []byte("f"), 0o600))

	testutil.FailErr(t, "symlink to outside/sub", os.Symlink(outsideSub, filepath.Join(granted, "link")))
	testutil.FailErr(t, "dangling symlink to outside/missing_sub", os.Symlink(filepath.Join(root, "outside", "missing_sub"), filepath.Join(granted, "dangling")))

	// Raw string paths preserve ".." before CanonicalPathOrMissing sees them.
	cases := map[string]string{
		granted + "/link/../secret.txt":     existingSecret,
		granted + "/link/../new_secret.txt": filepath.Join(root, "outside", "new_secret.txt"),
		granted + "/dangling/../new.txt":    filepath.Join(root, "outside", "new.txt"),
	}
	for raw, want := range cases {
		got, ok := CanonicalPathOrMissing(raw)
		if !ok || got != want {
			t.Errorf("CanonicalPathOrMissing(%q) = %q, %v; want %q, true", raw, got, ok, want)
		}
	}
	if got, ok := CanonicalPathOrMissing(regularFile + "/../secret.txt"); ok {
		t.Errorf("CanonicalPathOrMissing(%q) = %q, true; want refused", regularFile+"/../secret.txt", got)
	}
}

func TestCanonicalPathOrMissingHandlesEvalSymlinksNotExistRace(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "filepath.EvalSymlinks failed", err)
	sub := filepath.Join(root, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))

	statOK := func(string) (fs.FileInfo, error) { return nil, nil }
	evalNotExist := func(string) (string, error) { return "", fs.ErrNotExist }
	evalDenied := func(string) (string, error) { return "", fs.ErrPermission }

	missingLeaf := filepath.Join(sub, "vanished.txt")
	if got, ok := canonicalPathOrMissingWith(missingLeaf, statOK, evalNotExist); !ok || got != missingLeaf {
		t.Fatalf("canonicalPathOrMissingWith(%q, statOK, ErrNotExist) = (%q, %v), want (%q, true)", missingLeaf, got, ok, missingLeaf)
	}
	dotDotPath := sub + "/../vanished.txt"
	wantDotDot := filepath.Join(root, "vanished.txt")
	if got, ok := canonicalPathOrMissingWith(dotDotPath, statOK, evalNotExist); !ok || got != wantDotDot {
		t.Fatalf("canonicalPathOrMissingWith(%q, statOK, ErrNotExist) = (%q, %v), want (%q, true)", dotDotPath, got, ok, wantDotDot)
	}
	if got, ok := canonicalPathOrMissingWith(missingLeaf, statOK, evalDenied); ok {
		t.Fatalf("canonicalPathOrMissingWith(%q, statOK, ErrPermission) = (%q, true), want refused", missingLeaf, got)
	}
}
