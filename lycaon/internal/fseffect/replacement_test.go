package fseffect

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStagedReplacementRequiresPublicationAndRevalidates(t *testing.T) {
	root := t.TempDir()
	loc := Location{Root: root, Rel: "file"}
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(root, "file"), []byte("before"), 0o644))
	checked := false
	staged, result, err := StageReplace(ReplaceRequest{Location: loc, Source: bytes.NewBufferString("after"), Mode: 0o644, BeforeCommit: func(Target, Result) error { checked = true; return nil }})
	testutil.FailErr(t, "stage", err)
	defer staged.Close()
	got, err := os.ReadFile(filepath.Join(root, "file"))
	testutil.FailErr(t, "read unpublished", err)
	if string(got) != "before" || result.Bytes != 5 || checked {
		t.Fatalf("staging affected destination: %q %+v checked=%v", got, result, checked)
	}
	result, err = staged.Commit()
	testutil.FailErr(t, "publish", err)
	got, err = os.ReadFile(filepath.Join(root, "file"))
	testutil.FailErr(t, "read published", err)
	if string(got) != "after" || result.Publication != PublicationVerified || !checked {
		t.Fatalf("publication = %q %+v checked=%v", got, result, checked)
	}
	if _, err := staged.Commit(); err == nil {
		t.Fatal("published replacement was accepted twice")
	}
	staged.Close()
	staged.Close()
}

func TestAbandonedReplacementRemovesOnlyStaging(t *testing.T) {
	root := t.TempDir()
	staged, _, err := StageReplace(ReplaceRequest{Location: Location{Root: root, Rel: "file"}, Source: bytes.NewBufferString("after"), Mode: 0o644})
	testutil.FailErr(t, "stage", err)
	staged.Close()
	entries, err := os.ReadDir(root)
	testutil.FailErr(t, "read directory", err)
	if len(entries) != 0 {
		t.Fatalf("abandoned entries: %v", entries)
	}
	if _, err := staged.Commit(); err == nil {
		t.Fatal("abandoned replacement was accepted")
	}
}

func TestReplaceReturnsPublishedFileIdentity(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "record")
	res, err := Replace(ReplaceRequest{
		Location: Location{Root: root, Rel: "record"},
		Source:   bytes.NewBufferString("published"),
		Mode:     0o600,
	})
	testutil.FailErr(t, "replace record", err)
	if !res.Identity.Valid || res.Identity.Size != res.Bytes || res.Identity.ModTime.IsZero() {
		t.Fatalf("Identity = %+v, want valid identity for %d bytes", res.Identity, res.Bytes)
	}
	info, err := os.Lstat(target)
	testutil.FailErr(t, "lstat published record", err)
	if !res.Identity.Matches(info) {
		t.Fatalf("published Identity did not match lstat: identity=%+v info=%+v", res.Identity, info)
	}
	replaced, err := Replace(ReplaceRequest{
		Location: Location{Root: root, Rel: "record"},
		Source:   bytes.NewBufferString("other-bytes"),
		Mode:     0o600,
	})
	testutil.FailErr(t, "replace with second record", err)
	info2, err := os.Lstat(target)
	testutil.FailErr(t, "lstat replaced record", err)
	if res.Identity.Matches(info2) {
		t.Fatalf("stale Identity matched replaced file: old=%+v new=%+v", res.Identity, replaced.Identity)
	}
	if !replaced.Identity.Matches(info2) {
		t.Fatalf("replaced Identity did not match new file: id=%+v info=%+v", replaced.Identity, info2)
	}
	dirInfo, err := os.Lstat(root)
	testutil.FailErr(t, "lstat dir", err)
	if (FileIdentity{}).Matches(info2) || replaced.Identity.Matches(nil) || replaced.Identity.Matches(dirInfo) {
		t.Fatal("FileIdentity.Matches accepted invalid, nil, or directory FileInfo")
	}
	// Exercise the slow verification path (inject != nil disables fast stat path).
	slowRes, err := replace(ReplaceRequest{
		Location: Location{Root: root, Rel: "slow-record"},
		Source:   bytes.NewBufferString("slow-path"),
		Mode:     0o600,
	}, func(stage) error { return nil })
	testutil.FailErr(t, "slow replace record", err)
	slowInfo, err := os.Lstat(filepath.Join(root, "slow-record"))
	testutil.FailErr(t, "lstat slow record", err)
	if !slowRes.Identity.Valid || !slowRes.Identity.Matches(slowInfo) {
		t.Fatalf("slow-path Identity = %+v did not match lstat %+v", slowRes.Identity, slowInfo)
	}
}
