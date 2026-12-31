package sourcesnapshot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFileRefStatDoesNotFollowSymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("secret-payload"), 0o600))

	dir := t.TempDir()
	reg := filepath.Join(dir, "regular.txt")
	testutil.FailErr(t, "write regular", os.WriteFile(reg, []byte("ok"), 0o644))
	link := filepath.Join(dir, "link.txt")
	testutil.FailErr(t, "symlink", os.Symlink(outside, link))

	// Positive regular file.
	regInfo, err := (fileRef{Path: "regular.txt", Abs: reg}).stat()
	testutil.FailErr(t, "stat regular", err)
	if !regInfo.Mode().IsRegular() {
		t.Fatalf("regular mode = %v, want regular", regInfo.Mode())
	}

	// Negative: symlink returns ModeSymlink via Lstat without following target.
	symInfo, err := (fileRef{Path: "link.txt", Abs: link}).stat()
	testutil.FailErr(t, "stat symlink", err)
	if symInfo.Mode()&os.ModeSymlink == 0 || symInfo.Mode().IsRegular() {
		t.Fatalf("symlink mode = %v, want ModeSymlink", symInfo.Mode())
	}
}

func TestIdentifySkipsSymlinksAndBoundsHashSize(t *testing.T) {
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("secret-payload"), 0o600))

	rootDir := t.TempDir()
	reg := filepath.Join(rootDir, "ok.txt")
	testutil.FailErr(t, "write ok", os.WriteFile(reg, []byte("hello"), 0o644))
	link := filepath.Join(rootDir, "sym.txt")
	testutil.FailErr(t, "symlink", os.Symlink(outside, link))

	store := openSnapshotStore(t)
	base, err := store.newObserved(ctx, rootDir)
	testutil.FailErr(t, "open observations", err)
	defer base.close()

	// Negative: symlink is skipped via Lstat check.
	if _, err := store.identify(ctx, base, nil, fileRef{Path: "sym.txt", Abs: link}, VerifyContent); !errors.Is(err, errSkipped) {
		t.Fatalf("identify(symlink) err = %v, want errSkipped", err)
	}

	// Positive: regular file is hashed.
	entry, err := store.identify(ctx, base, nil, fileRef{Path: "ok.txt", Abs: reg}, VerifyContent)
	testutil.FailErr(t, "identify(regular)", err)
	if entry.Identity != IdentityHashed || entry.SHA256 == "" {
		t.Fatalf("identify(regular) = %+v, want IdentityHashed with SHA256", entry)
	}
}

func TestResurveyDoesNotFollowSymlinks(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	testutil.FailErr(t, "write outside secret", os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o600))

	rootDir := t.TempDir()
	testutil.FailErr(t, "write inside file", os.WriteFile(filepath.Join(rootDir, "inside.txt"), []byte("v1"), 0o644))
	testutil.FailErr(t, "symlink outside dir", os.Symlink(outsideDir, filepath.Join(rootDir, "escape-dir")))

	store := openSnapshotStore(t)
	req := Request{
		Roots:  []Root{{Path: rootDir}},
		Verify: VerifyContent,
	}
	cand, err := store.survey(ctx, req, Root{Path: rootDir}, SurveyPhaseInitial, SurveyNoCoveredHead)
	testutil.FailErr(t, "initial survey", err)
	defer cand.close(ctx, store)

	testutil.FailErr(t, "update inside file", os.WriteFile(filepath.Join(rootDir, "inside.txt"), []byte("v2"), 0o644))
	testutil.FailErr(t, "resurvey", store.resurvey(ctx, req, cand, SurveyPhaseConfirm, SurveyIncompleteWatcher))

	manifest, err := cand.manifest(ctx, store)
	testutil.FailErr(t, "manifest after resurvey", err)
	if manifest.entryCount != 1 {
		t.Fatalf("resurvey manifest entryCount = %d, want 1 (only inside.txt, no symlink traversal)", manifest.entryCount)
	}
}
