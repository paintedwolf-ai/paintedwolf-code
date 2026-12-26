//go:build darwin || linux

package workspacebaseline_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"github.com/lycaon/lycaon/internal/projectroot"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"golang.org/x/sys/unix"
)

func TestBaselineEvidence(t *testing.T) {
	for _, edit := range []string{"untouched", "mode", "body", "link", "unknown"} {
		t.Run(edit, func(t *testing.T) {
			ctx, branch, root := t.Context(), t.TempDir(), t.TempDir()
			path := filepath.Join(branch, "item")
			stamp := time.Unix(1700000000, 0)
			link := func(target string) {
				testutil.FailErr(t, "link item", os.Symlink(target, path))
				ts := unix.NsecToTimeval(stamp.UnixNano())
				testutil.FailErr(t, "stamp link", unix.Lutimes(path, []unix.Timeval{ts, ts}))
			}
			put := func(body string) {
				writeFile(t, path, []byte(body), 0o644)
				testutil.FailErr(t, "stamp file", os.Chtimes(path, stamp, stamp))
			}
			if edit == "link" {
				link("old")
			} else {
				put("old")
			}
			blobs := sourceblob.New(filepath.Join(root, "source-content"))
			store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))
			roots := singleRoots()
			manifest, err := store.Capture(ctx, "job", workspacebaseline.Branch(roots, branch))
			testutil.FailErr(t, "capture baseline", err)
			want := workspacebaseline.ChangeModified
			switch edit {
			case "untouched":
				want = ""
			case "mode":
				testutil.FailErr(t, "make executable", os.Chmod(path, 0o755))
			case "link":
				testutil.FailErr(t, "remove link", os.Remove(path))
				link("new")
			case "body":
				put("new")
			case "unknown":
				testutil.FailErr(t, "prepare legacy manifest", os.Chmod(manifest, 0o600))
				db, err := sql.Open("sqlite", manifest)
				testutil.FailErr(t, "open manifest", err)
				_, err = db.ExecContext(ctx, "UPDATE files SET opaque=1, sha256=''")
				testutil.FailErr(t, "represent an unpinned file without a digest", err)
				testutil.FailErr(t, "close manifest", db.Close())
			}
			reader, err := workspacebaseline.Open(ctx, manifest, blobs)
			testutil.FailErr(t, "open baseline", err)
			t.Cleanup(func() { _ = reader.Close() })
			delta, deltaErr := reader.ChangeSet(ctx, roots, branch)
			detail, detailErr := reader.ComparePath(ctx, roots, branch, "item")
			overlay, sealErr := store.CaptureOverlay(ctx, "overlay", manifest, roots, branch)
			if edit == "unknown" {
				testutil.FailErr(t, "seal legacy branch", sealErr)
				dropErr := reader.EachChange(ctx, roots, branch, func(path string) error { t.Errorf("reported %q without evidence", path); return nil })
				proof, proofErr := reader.Survey(ctx, roots, branch)
				testutil.FailErr(t, "inspect legacy branch", proofErr)
				if detailErr == nil || deltaErr != nil || proof.Unproven == nil || len(proof.Changed) != 0 || dropErr == nil || len(delta) != 0 || detail.Kind != "" || overlay.Path == "" || overlay.Changed != 0 {
					t.Fatalf("disposal error %v, missing evidence gave changes %v (%v), detail %v (%v), overlay %v (%v)", dropErr, delta, deltaErr, detail, detailErr, overlay, sealErr)
				}
				return
			}
			testutil.FailErr(t, "inspect branch", deltaErr)
			testutil.FailErr(t, "inspect path", detailErr)
			testutil.FailErr(t, "seal changes", sealErr)
			expected := 1
			if want == "" {
				expected = 0
			}
			if detail.Kind != want || len(delta) != expected || overlay.Changed != expected || expected == 1 && (delta[0].Path != "item" || delta[0].Kind != want) {
				t.Fatalf("want %q, got changes %v, detail %v, overlay %v", want, delta, detail, overlay)
			}
		})
	}
}

// BenchmarkCaptureOversized measures the cost of preserving identity without pinning the body.
func BenchmarkCaptureOversized(b *testing.B) {
	root, branch := b.TempDir(), b.TempDir()
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	const size = 64 << 20
	for _, name := range []string{"a", "b", "c", "d"} {
		testutil.FailErr(b, "create large file", os.WriteFile(filepath.Join(branch, name), make([]byte, size/4), 0o644))
	}
	capture := func(b *testing.B) string {
		manifest, err := store.Capture(b.Context(), "job", workspacebaseline.Branch(singleRoots(), branch))
		testutil.FailErr(b, "capture", err)
		return manifest
	}
	b.Run("capture", func(b *testing.B) {
		for b.Loop() {
			capture(b)
		}
	})
	manifest := capture(b)
	reader, err := workspacebaseline.Open(b.Context(), manifest, workspacebaseline.ContentStore(manifest))
	testutil.FailErr(b, "open", err)
	defer func() { _ = reader.Close() }()
	b.Run("inspect", func(b *testing.B) {
		for b.Loop() {
			changes, err := reader.ChangeSet(b.Context(), singleRoots(), branch)
			testutil.FailErr(b, "inspect", err)
			if len(changes) != 0 {
				b.Fatalf("unchanged files reported: %v", changes)
			}
		}
	})
	b.Run("seal", func(b *testing.B) {
		for b.Loop() {
			_, err := store.CaptureOverlay(b.Context(), "job", manifest, singleRoots(), branch)
			testutil.FailErr(b, "seal", err)
		}
	})
}

func TestOversizedBaselineEvidence(t *testing.T) {
	ctx, branch, root := t.Context(), t.TempDir(), t.TempDir()
	path := filepath.Join(branch, "big")
	stamp := time.Unix(1700000000, 0)
	body := bytes.Repeat([]byte("w"), workspacebaseline.MaxContentBytes+1)
	put := func(p string) {
		writeFile(t, p, body, 0o644)
		testutil.FailErr(t, "stamp body", os.Chtimes(p, stamp, stamp))
	}
	put(path)
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))
	roots := singleRoots()
	walk := workspacebaseline.Branch(roots, branch)
	manifest, err := store.Capture(ctx, "base", walk)
	testutil.FailErr(t, "capture", err)
	r, err := workspacebaseline.Open(ctx, manifest, blobs)
	testutil.FailErr(t, "read", err)
	defer func() { _ = r.Close() }()
	file, found, err := r.Lookup(ctx, "big")
	testutil.FailErr(t, "lookup", err)
	if !found || !file.Opaque || file.SHA256 == "" {
		t.Fatalf("expected an unpinned digest, got %+v", file)
	}
	if _, err := blobs.GetSHA(file.SHA256); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no stored body, got %v", err)
	}
	body[0] = 'x'
	put(path)
	detail, err := r.ComparePath(ctx, roots, branch, "big")
	testutil.FailErr(t, "read path", err)
	survey, err := r.Survey(ctx, roots, branch)
	testutil.FailErr(t, "survey", err)
	overlay, err := store.CaptureOverlay(ctx, "changed", manifest, roots, branch)
	testutil.FailErr(t, "seal overlay", err)
	if detail.Kind != workspacebaseline.ChangeModified || survey.Unproven != nil || len(survey.Changed) != 1 || survey.Changed[0].Path != "big" || overlay.Changed != 1 {
		t.Fatalf("changed bytes: detail %v, survey %+v, sealed %+v", detail, survey, overlay)
	}
	restored := t.TempDir()
	_, err = workspacebaseline.Materialize(ctx, manifest, overlay.Path, blobs, roots, restored, nil)
	testutil.FailErr(t, "materialize", err)
	got, err := os.ReadFile(filepath.Join(restored, "big"))
	testutil.FailErr(t, "read restored bytes", err)
	if !bytes.Equal(got, body) {
		t.Fatal("overlay lost changed large bytes")
	}
	replacement := filepath.Join(root, "replacement")
	put(replacement)
	published, err := store.Capture(ctx, "race", func(ctx context.Context, visit func(workspacebaseline.CaptureFile) error) error {
		return walk(ctx, func(f workspacebaseline.CaptureFile) error {
			testutil.FailErr(t, "replace before read", os.Rename(replacement, path))
			return visit(f)
		})
	})
	if !errors.Is(err, sourceblob.ErrFileChanged) || published != "" {
		t.Fatalf("path replacement published %q, error %v", published, err)
	}
}

func TestBranchRejectsRootSubstitution(t *testing.T) {
	for _, target := range []string{"outside", "sibling"} {
		t.Run(target, func(t *testing.T) {
			ctx, branch, root := t.Context(), t.TempDir(), t.TempDir()
			roots := twoRoots(t)
			roots[0].ID = "11111111-1111-4111-8111-111111111111"
			roots[1].ID = "22222222-2222-4222-8222-222222222222"
			primary, err := projectroot.BranchDirForID(roots[0].ID)
			testutil.FailErr(t, "primary", err)
			shared, err := projectroot.BranchDirForID(roots[1].ID)
			testutil.FailErr(t, "shared", err)
			other := t.TempDir()
			for _, dir := range []string{filepath.Join(branch, primary), other} {
				writeFile(t, filepath.Join(dir, "item"), []byte("original"), 0o644)
			}
			subdir := filepath.Join(branch, shared)
			testutil.FailErr(t, "create shared", os.MkdirAll(subdir, 0o755))
			blobs := sourceblob.New(filepath.Join(root, "source-content"))
			store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))
			walk := workspacebaseline.Branch(roots, branch)
			manifest, err := store.Capture(ctx, "base", walk)
			testutil.FailErr(t, "capture", err)
			r, err := workspacebaseline.Open(ctx, manifest, blobs)
			testutil.FailErr(t, "open", err)
			defer func() { _ = r.Close() }()
			testutil.FailErr(t, "remove empty root", os.Remove(subdir))
			if target == "sibling" {
				other = primary
			}
			testutil.FailErr(t, "substitute root", os.Symlink(other, subdir))
			const dst = "@shared/item"
			detail, pathErr := r.ComparePath(ctx, roots, branch, dst)
			matched, moveErr := r.MoveUnchanged(ctx, roots, branch, workspacebaseline.PathMove{From: "item", To: dst})
			survey, inspectErr := r.Survey(ctx, roots, branch)
			overlay, sealErr := store.CaptureOverlay(ctx, "overlay", manifest, roots, branch)
			captured, captureErr := store.Capture(ctx, "capture", walk)
			if pathErr == nil || detail.HasAfter || matched || moveErr == nil || inspectErr == nil || len(survey.Changed) > 0 || sealErr == nil || overlay.Path != "" || captureErr == nil || captured != "" {
				t.Fatalf("substitution: path %v / %v, match %t / %v, survey %v / %v, overlay %v / %v, capture %q / %v", detail, pathErr, matched, moveErr, survey, inspectErr, overlay, sealErr, captured, captureErr)
			}
		})
	}
}
