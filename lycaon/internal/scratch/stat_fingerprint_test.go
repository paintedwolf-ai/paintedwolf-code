package scratch_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBoundedStatCacheDetectsPreservedMtimeTamperAndBoundsSessionChurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "body.txt")
	testutil.FailErr(t, "write original", os.WriteFile(path, []byte("original"), 0o444))
	origInfo, err := os.Lstat(path)
	testutil.FailErr(t, "lstat original", err)

	cache := scratch.NewBoundedStatCacheWithLimits(4, 4)
	cache.Record("sess-1", "results/id/body.txt", "digest-1", origInfo)
	if !cache.Matches("sess-1", "results/id/body.txt", "digest-1", origInfo) {
		t.Fatal("expected warm cache hit for unchanged file")
	}

	// Same-size in-place tamper restoring original mtime and 0444 mode still
	// advances ctime on POSIX filesystems, invalidating the cache.
	testutil.FailErr(t, "chmod writable", os.Chmod(path, 0o600))
	testutil.FailErr(t, "same-size overwrite", os.WriteFile(path, []byte("TAMPERED"), 0o600))
	testutil.FailErr(t, "restore mtime", os.Chtimes(path, origInfo.ModTime(), origInfo.ModTime()))
	testutil.FailErr(t, "restore readonly mode", os.Chmod(path, 0o444))
	tamperedInfo, err := os.Lstat(path)
	testutil.FailErr(t, "lstat tampered", err)
	if cache.Matches("sess-1", "results/id/body.txt", "digest-1", tamperedInfo) {
		t.Fatal("cache matched after same-size in-place tamper with preserved mtime")
	}

	// Session churn stays bounded by maxSessions.
	for i := 0; i < 20; i++ {
		cache.Record(fmt.Sprintf("churn-%d", i), "results/x/body.txt", "d", origInfo)
	}
	if got := cache.SessionCount(); got > 4 {
		t.Fatalf("session cache grew past bound: got %d want <= 4", got)
	}
	cache.ForgetSession("churn-19")
	if got := cache.SessionCount(); got > 3 {
		t.Fatalf("ForgetSession did not retire session: count=%d", got)
	}
}
