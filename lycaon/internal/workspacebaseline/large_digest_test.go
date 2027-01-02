package workspacebaseline

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceobservation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCaptureLargeFileRecordsDigestWithoutPinningBody(t *testing.T) {
	root := t.TempDir()
	branch := t.TempDir()
	large := bytes.Repeat([]byte("L"), MaxContentBytes+1)
	testutil.FailErr(t, "write large", os.WriteFile(filepath.Join(branch, "big.bin"), large, 0o644))

	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := New(nil, blobs, filepath.Join(root, "manifests"))
	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}
	manifestPath, err := store.Capture(t.Context(), "job", Branch(roots, branch))
	testutil.FailErr(t, "capture", err)

	reader, err := Open(t.Context(), manifestPath, blobs)
	testutil.FailErr(t, "open", err)
	defer func() { _ = reader.Close() }()

	entry, ok, err := reader.Lookup(t.Context(), "big.bin")
	testutil.FailErr(t, "lookup", err)
	if !ok {
		t.Fatal("big.bin missing from manifest")
	}
	sum := sha256.Sum256(large)
	wantSHA := hex.EncodeToString(sum[:])
	if !entry.HasDigest() || entry.SHA256 != wantSHA {
		t.Fatalf("digest = (%v, %q), want (true, %q)", entry.HasDigest(), entry.SHA256, wantSHA)
	}
	if entry.HasContent() {
		t.Fatal("large file should not report HasContent() == true")
	}
	if _, err := reader.Body(t.Context(), "big.bin", entry); err == nil {
		t.Fatal("expected Body() to fail for unpinned large file")
	}
	var out bytes.Buffer
	if err := blobs.CopySHA(t.Context(), wantSHA, &out); err == nil {
		t.Fatal("large file body was unexpectedly pinned in blob store")
	}
}

func TestCaptureLargeFileReusesObservedDigest(t *testing.T) {
	root := t.TempDir()
	projectDir := t.TempDir()
	branchDir := t.TempDir()
	large := bytes.Repeat([]byte("M"), MaxContentBytes+1)
	sum := sha256.Sum256(large)
	wantSHA := hex.EncodeToString(sum[:])

	projFile := filepath.Join(projectDir, "media.bin")
	branchFile := filepath.Join(branchDir, "media.bin")
	testutil.FailErr(t, "write project", os.WriteFile(projFile, large, 0o644))
	projInfo, err := os.Lstat(projFile)
	testutil.FailErr(t, "stat project", err)
	testutil.FailErr(t, "write branch", os.WriteFile(branchFile, large, 0o644))
	testutil.FailErr(t, "match mtime", os.Chtimes(branchFile, projInfo.ModTime(), projInfo.ModTime()))

	obs := sourceobservation.New(filepath.Join(root, "source-observations.db"))
	t.Cleanup(func() { _ = obs.Close() })
	testutil.FailErr(t, "put observation", obs.Put(t.Context(), fspath.CanonicalPath(projectDir), []sourceobservation.File{{
		Path:       "media.bin",
		SHA256:     wantSHA,
		Size:       projInfo.Size(),
		Mode:       int64(projInfo.Mode()),
		ModifiedNS: projInfo.ModTime().UnixNano(),
		Settled:    fspath.ObserveFile(projInfo),
	}}))

	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := New(nil, blobs, filepath.Join(root, "manifests"))
	store.SetObservations(obs)
	streamed := 0
	store.onStreamHash = func(string) { streamed++ }

	roots := []projectroot.RootRef{{ID: "root", Path: projectDir, IsPrimary: true}}
	manifestPath, err := store.Capture(t.Context(), "job-reuse", Branch(roots, branchDir))
	testutil.FailErr(t, "capture reuse", err)
	if streamed != 0 {
		t.Fatalf("streamed = %d, want 0 when observation matches", streamed)
	}
	reader, err := Open(t.Context(), manifestPath, blobs)
	testutil.FailErr(t, "open", err)
	entry, ok, err := reader.Lookup(t.Context(), "media.bin")
	testutil.FailErr(t, "lookup", err)
	testutil.FailErr(t, "close", reader.Close())
	if !ok || !entry.HasDigest() || entry.HasContent() || entry.SHA256 != wantSHA {
		t.Fatalf("reused entry = %+v, want digest %q without content", entry, wantSHA)
	}

	// Touching branch mtime forces a stream hash instead of trusting the observation.
	later := projInfo.ModTime().Add(2 * time.Second)
	testutil.FailErr(t, "touch branch", os.Chtimes(branchFile, later, later))
	_, err = store.Capture(t.Context(), "job-mtime", Branch(roots, branchDir))
	testutil.FailErr(t, "capture mtime mismatch", err)
	if streamed != 1 {
		t.Fatalf("streamed = %d, want 1 after branch mtime mismatch", streamed)
	}

	// Restoring branch mtime while mutating the project file invalidates the settled proof.
	testutil.FailErr(t, "restore branch mtime", os.Chtimes(branchFile, projInfo.ModTime(), projInfo.ModTime()))
	testutil.FailErr(t, "mutate project", os.WriteFile(projFile, bytes.Repeat([]byte("N"), MaxContentBytes+1), 0o644))
	_, err = store.Capture(t.Context(), "job-proj-changed", Branch(roots, branchDir))
	testutil.FailErr(t, "capture project changed", err)
	if streamed != 2 {
		t.Fatalf("streamed = %d, want 2 after project file changed", streamed)
	}
}

func TestCaptureLargeFileRefusesConcurrentModification(t *testing.T) {
	root := t.TempDir()
	branch := t.TempDir()
	largePath := filepath.Join(branch, "moving.bin")
	testutil.FailErr(t, "write large", os.WriteFile(largePath, bytes.Repeat([]byte("A"), MaxContentBytes+1), 0o644))

	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := New(nil, blobs, filepath.Join(root, "manifests"))
	store.onStreamHash = func(abs string) {
		// Replace the file right before streaming so stat identity changes.
		_ = os.WriteFile(abs, bytes.Repeat([]byte("B"), MaxContentBytes+2), 0o644)
	}

	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}
	_, err := store.Capture(t.Context(), "job-moving", Branch(roots, branch))
	if !errors.Is(err, sourceblob.ErrFileChanged) {
		t.Fatalf("err = %v, want %v", err, sourceblob.ErrFileChanged)
	}
}
