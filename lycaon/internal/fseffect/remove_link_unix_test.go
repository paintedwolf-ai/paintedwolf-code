//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func linkDigestHex(target string) string {
	sum := sha256.Sum256([]byte(target))
	return hex.EncodeToString(sum[:])
}

func TestConditionalLinkRemoveDeletesMatchingLinkWithoutAffectingTarget(t *testing.T) {
	root := t.TempDir()
	targetPath := filepath.Join(root, "target.txt")
	testutil.FailErr(t, "seed target", os.WriteFile(targetPath, []byte("keep-target"), 0o600))
	linkPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "create symlink", os.Symlink("target.txt", linkPath))

	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("target.txt"),
	})
	testutil.FailErr(t, "conditional link remove", err)

	if _, statErr := os.Lstat(linkPath); !os.IsNotExist(statErr) {
		t.Fatalf("matching link still exists: %v", statErr)
	}
	got, readErr := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target", readErr)
	if string(got) != "keep-target" {
		t.Fatalf("link target modified: %q", got)
	}
}

func TestConditionalLinkRemovePreservesRegularReplacement(t *testing.T) {
	root := t.TempDir()
	entryPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "seed replacement file", os.WriteFile(entryPath, []byte("replacement-data"), 0o600))

	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("original-target.txt"),
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("Remove error = %v, want symbolic link changed conflict", err)
	}
	got, readErr := os.ReadFile(entryPath)
	testutil.FailErr(t, "read replacement", readErr)
	if string(got) != "replacement-data" {
		t.Fatalf("replacement file changed: %q", got)
	}
}

func TestConditionalLinkRemovePreservesChangedLinkTarget(t *testing.T) {
	root := t.TempDir()
	linkPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "create changed symlink", os.Symlink("other-target.txt", linkPath))

	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("original-target.txt"),
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("Remove error = %v, want symbolic link changed conflict", err)
	}
	gotTarget, readErr := os.Readlink(linkPath)
	testutil.FailErr(t, "readlink after refused remove", readErr)
	if gotTarget != "other-target.txt" {
		t.Fatalf("changed link target = %q, want other-target.txt", gotTarget)
	}
}

func TestConditionalLinkRemoveRaceBeforeStagePreservesReplacement(t *testing.T) {
	root := t.TempDir()
	entryPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "create initial symlink", os.Symlink("original-target.txt", entryPath))

	prevHook := testHookBeforeLinkStage
	testHookBeforeLinkStage = func() {
		testutil.FailErr(t, "unlink initial symlink", os.Remove(entryPath))
		testutil.FailErr(t, "write raced replacement", os.WriteFile(entryPath, []byte("raced-regular"), 0o600))
	}
	t.Cleanup(func() { testHookBeforeLinkStage = prevHook })

	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("original-target.txt"),
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("Remove error = %v, want symbolic link changed conflict", err)
	}
	got, readErr := os.ReadFile(entryPath)
	testutil.FailErr(t, "read raced replacement", readErr)
	if string(got) != "raced-regular" {
		t.Fatalf("raced replacement = %q, want raced-regular", got)
	}
}

func TestConditionalLinkRemoveRaceDuringVerifyPreservesConcurrentReplacement(t *testing.T) {
	root := t.TempDir()
	entryPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "create stale symlink", os.Symlink("changed-target.txt", entryPath))

	prevHook := testHookBeforeLinkVerify
	testHookBeforeLinkVerify = func() {
		testutil.FailErr(t, "write concurrent replacement", os.WriteFile(entryPath, []byte("concurrent-winner"), 0o600))
	}
	t.Cleanup(func() { testHookBeforeLinkVerify = prevHook })

	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("original-target.txt"),
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("Remove error = %v, want symbolic link changed conflict", err)
	}
	got, readErr := os.ReadFile(entryPath)
	testutil.FailErr(t, "read concurrent replacement", readErr)
	if string(got) != "concurrent-winner" {
		t.Fatalf("concurrent replacement = %q, want concurrent-winner", got)
	}
}

func TestConditionalLinkRemoveRaceBeforeStageDirectoryRestored(t *testing.T) {
	root := t.TempDir()
	entryPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "create initial symlink", os.Symlink("original-target.txt", entryPath))

	prevHook := testHookBeforeLinkStage
	testHookBeforeLinkStage = func() {
		testutil.FailErr(t, "unlink initial symlink", os.Remove(entryPath))
		testutil.FailErr(t, "create raced directory", os.Mkdir(entryPath, 0o700))
		testutil.FailErr(t, "seed file inside raced dir", os.WriteFile(filepath.Join(entryPath, "keep.txt"), []byte("dir-data"), 0o600))
	}
	t.Cleanup(func() { testHookBeforeLinkStage = prevHook })

	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("original-target.txt"),
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link changed before removal") {
		t.Fatalf("Remove error = %v, want symbolic link changed conflict", err)
	}
	info, statErr := os.Lstat(entryPath)
	testutil.FailErr(t, "lstat restored directory", statErr)
	if !info.IsDir() {
		t.Fatalf("restored entry mode = %v, want directory", info.Mode())
	}
	got, readErr := os.ReadFile(filepath.Join(entryPath, "keep.txt"))
	testutil.FailErr(t, "read file inside restored dir", readErr)
	if string(got) != "dir-data" {
		t.Fatalf("restored dir content = %q, want dir-data", got)
	}
}

func TestConditionalLinkRemoveMissingEntryPreservesNotExist(t *testing.T) {
	root := t.TempDir()
	_, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "missing.txt"},
		LinkSHA256: linkDigestHex("target.txt"),
	})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove missing error = %v, want os.ErrNotExist", err)
	}
}

func TestConditionalLinkRemoveKeepsTheLinkWhenBeforeCommitRefuses(t *testing.T) {
	root := t.TempDir()
	linkPath := filepath.Join(root, "alias.txt")
	testutil.FailErr(t, "create symlink", os.Symlink("target.txt", linkPath))
	refused := errors.New("refused")
	pub, err := Remove(RemoveRequest{Kind: RemoveLink,
		Location:   Location{Root: root, Rel: "alias.txt"},
		LinkSHA256: linkDigestHex("target.txt"),
		BeforeCommit: func(target Target) error {
			info, err := target.Lstat()
			testutil.FailErr(t, "inspect link set aside", err)
			if _, err := os.Lstat(linkPath); info.Mode()&os.ModeSymlink == 0 || !os.IsNotExist(err) {
				t.Errorf("check ran with mode %v and old name %v, want the link set aside", info.Mode(), err)
			}
			return refused
		},
	})
	if pub != PublicationNotCommitted || !errors.Is(err, refused) {
		t.Fatalf("Remove = (%v, %v), want (not committed, %v)", pub, err, refused)
	}
	if text, err := os.Readlink(linkPath); err != nil || text != "target.txt" {
		t.Fatalf("link after refusal = %q, %v", text, err)
	}
}
