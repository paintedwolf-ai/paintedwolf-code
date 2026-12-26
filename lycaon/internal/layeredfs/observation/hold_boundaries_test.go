package observation

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHashBoundedFileBoundary(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	testutil.FailErr(t, "write small", os.WriteFile(small, []byte("hello"), 0o644))

	// Positive: within bound returns digest and exact length.
	digest, n, ok := hashBoundedFile(small, 5, 16)
	if !ok || n != 5 || digest == "" {
		t.Fatalf("hashBoundedFile(small) = (%q, %d, %v), want ok=true n=5", digest, n, ok)
	}

	// Negative: declared fileSize > maxBytes or < 0 rejected before reading.
	if _, _, ok := hashBoundedFile(small, 17, 16); ok {
		t.Fatal("hashBoundedFile accepted fileSize > maxBytes")
	}
	if _, _, ok := hashBoundedFile(small, -1, 16); ok {
		t.Fatal("hashBoundedFile accepted negative fileSize")
	}

	// Negative: actual file larger than maxBytes even if declared fileSize is small is rejected by LimitReader.
	big := filepath.Join(dir, "big.txt")
	testutil.FailErr(t, "write big", os.WriteFile(big, []byte("0123456789abcdef0123456789"), 0o644))
	if _, _, ok := hashBoundedFile(big, 4, 8); ok {
		t.Fatal("hashBoundedFile accepted actual content exceeding maxBytes")
	}
}

func TestTrunkChangeDoesNotHashThroughASymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte("secret-data"), 0o600))

	trunk := t.TempDir()
	testutil.FailErr(t, "write reg", os.WriteFile(filepath.Join(trunk, "reg.txt"), []byte("hello"), 0o644))
	testutil.FailErr(t, "symlink outside", os.Symlink(outside, filepath.Join(trunk, "sym.txt")))

	tracker := &Tracker{
		clock:     time.Now,
		rootsByID: map[string]layeredfs.RootSpec{"primary": {ID: "primary", TrunkPath: trunk}},
	}
	for rel, wantDigest := range map[string]bool{"reg.txt": true, "sym.txt": false} {
		var change TrunkChangeEvent
		populateTrunkChangeFromDiskLocked(tracker, &change, layeredfs.QualifiedPath{RootID: "primary", Rel: rel})
		if (change.NewSHA256 != "") != wantDigest {
			t.Errorf("change of %s = %+v, want a digest: %v", rel, change, wantDigest)
		}
	}
}
