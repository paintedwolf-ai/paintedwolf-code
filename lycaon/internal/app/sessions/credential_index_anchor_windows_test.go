//go:build windows

package sessions

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCredentialWindowsPinnedRootAnchorAllowsRenameAndDetectsReplacement(t *testing.T) {
	parent := t.TempDir()
	rootDir := filepath.Join(parent, "attached-root")
	movedDir := filepath.Join(parent, "moved-root")
	testutil.FailErr(t, "mkdir attached-root", os.MkdirAll(rootDir, 0o755))

	watchBaseline := descriptors.Process().Snapshot().ByClass[descriptors.Watch]
	anchor, err := openPinnedRootAnchor(descriptors.Process(), rootDir)
	if err != nil {
		t.Fatalf("openPinnedRootAnchor refused a live Windows directory: %v", err)
	}
	releaseOwner := sync.OnceFunc(anchor.releaseOwner)
	t.Cleanup(releaseOwner)

	raw := anchor.rawHandle()
	if raw == nil {
		t.Fatal("expected live pinned handle")
	}
	if !anchor.acquire() {
		t.Fatal("expected reader acquire to succeed on live anchor")
	}
	releaseReader := sync.OnceFunc(anchor.release)
	t.Cleanup(releaseReader)

	// Delete-sharing allows renaming the attached root while both owner and reader hold the pin.
	testutil.FailErr(t, "rename pinned Windows root", os.Rename(rootDir, movedDir))
	testutil.FailErr(t, "create replacement root", os.MkdirAll(rootDir, 0o755))

	replacementInfo, err := os.Lstat(rootDir)
	testutil.FailErr(t, "lstat replacement root", err)
	if sameRootFSIdentity(anchor.identity(), replacementInfo) {
		t.Fatal("pinned Windows anchor matched replacement directory identity")
	}
	movedInfo, err := os.Lstat(movedDir)
	testutil.FailErr(t, "lstat moved root", err)
	if !sameRootFSIdentity(anchor.identity(), movedInfo) {
		t.Fatal("pinned Windows anchor lost identity of renamed original directory")
	}

	// Owner release keeps handle pinned until the reader finishes, then final release closes handle and lease.
	releaseOwner()
	if anchor.isClosed() || anchor.refCount() != 1 {
		t.Fatalf("after releaseOwner with active reader: closed=%v refs=%d", anchor.isClosed(), anchor.refCount())
	}
	if _, statErr := raw.Stat(); statErr != nil {
		t.Fatalf("pinned handle closed while reader still active: %v", statErr)
	}
	releaseReader()
	if !anchor.isClosed() || anchor.refCount() != 0 {
		t.Fatalf("after final release: closed=%v refs=%d", anchor.isClosed(), anchor.refCount())
	}
	if _, statErr := raw.Stat(); statErr == nil {
		t.Fatal("underlying Windows handle remained open after final release")
	}
	if got := descriptors.Process().Snapshot().ByClass[descriptors.Watch]; got != watchBaseline {
		t.Fatalf("watch descriptor count after anchor release = %d, want %d", got, watchBaseline)
	}
}
