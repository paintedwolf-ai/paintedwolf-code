package fseffect

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinkPublishesEntryWithoutFollowingReplacedTarget(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "target"), []byte("kept"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	loc := Location{Root: root, Rel: "link"}
	if pub, err := Link(LinkRequest{Location: loc, Target: "target"}); err != nil || !pub.Committed() {
		t.Fatalf("Link failed: pub=%v err=%v", pub, err)
	}
	if got, err := os.Readlink(filepath.Join(root, "link")); err != nil || got != "target" {
		t.Fatalf("created link = %q, %v", got, err)
	}
	if pub, err := Link(LinkRequest{Location: loc, Target: "missing"}); !errors.Is(err, os.ErrExist) || pub != PublicationNotCommitted {
		t.Fatalf("no-force replacement = (%v, %v), want (not committed, ErrExist)", pub, err)
	}
	if pub, err := Link(LinkRequest{Location: loc, Target: "missing", Replace: true}); err != nil || !pub.Committed() {
		t.Fatalf("Link replace failed: pub=%v err=%v", pub, err)
	}
	if got, err := os.Readlink(filepath.Join(root, "link")); err != nil || got != "missing" {
		t.Fatalf("replaced link = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "target")); err != nil || string(got) != "kept" {
		t.Fatalf("original target = %q, %v", got, err)
	}
}

func TestLinkNoReplacePreservesOccupantCreatedInBeforeCommit(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "link")
	loc := Location{Root: root, Rel: "link"}
	pub, err := Link(LinkRequest{
		Location: loc,
		Target:   "target",
		Replace:  false,
		BeforeCommit: func(Target) error {
			return os.WriteFile(dest, []byte("occupant"), 0o600)
		},
	})
	if !errors.Is(err, os.ErrExist) || pub != PublicationNotCommitted {
		t.Fatalf("Link with concurrent occupant = (%v, %v), want (not committed, ErrExist)", pub, err)
	}
	info, statErr := os.Lstat(dest)
	testutil.FailErr(t, "stat occupant", statErr)
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("occupant regular file was replaced by symlink")
	}
	got, readErr := os.ReadFile(dest)
	testutil.FailErr(t, "read occupant", readErr)
	if string(got) != "occupant" {
		t.Fatalf("occupant content = %q, want %q", got, "occupant")
	}
}

func TestHardLinkRetainsAndReplacesInodeWithoutFollowingSymlink(t *testing.T) {
	root, retainRoot := t.TempDir(), t.TempDir()
	origPath := filepath.Join(root, "a.txt")
	peerPath := filepath.Join(root, "b.txt")
	testutil.FailErr(t, "write a.txt", os.WriteFile(origPath, []byte("v1\n"), 0o600))
	testutil.FailErr(t, "link b.txt", os.Link(origPath, peerPath))

	srcLoc := Location{Root: root, Rel: "a.txt"}
	retainLoc := Location{Root: retainRoot, Rel: "sub/retained-a"}
	testutil.FailErr(t, "retain hard link", HardLink(HardLinkRequest{
		Source:   srcLoc,
		Location: retainLoc,
		DirMode:  0o700,
	}))
	if err := HardLink(HardLinkRequest{Source: srcLoc, Location: retainLoc}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist without Replace, got %v", err)
	}

	// Overwrite both a.txt and b.txt with new inodes, then restore from retained link.
	_, err := Replace(ReplaceRequest{Location: srcLoc, Mode: 0o600, Source: bytes.NewReader([]byte("v2\n"))})
	testutil.FailErr(t, "replace a.txt", err)
	_, err = Replace(ReplaceRequest{Location: Location{Root: root, Rel: "b.txt"}, Mode: 0o600, Source: bytes.NewReader([]byte("v2\n"))})
	testutil.FailErr(t, "replace b.txt", err)

	testutil.FailErr(t, "restore a.txt from retained link", HardLink(HardLinkRequest{
		Source:   retainLoc,
		Location: srcLoc,
		Replace:  true,
	}))
	testutil.FailErr(t, "restore b.txt from retained link", HardLink(HardLinkRequest{
		Source:   retainLoc,
		Location: Location{Root: root, Rel: "b.txt"},
		Replace:  true,
	}))
	infoA, err := os.Lstat(origPath)
	testutil.FailErr(t, "lstat a.txt", err)
	infoB, err := os.Lstat(peerPath)
	testutil.FailErr(t, "lstat b.txt", err)
	if !os.SameFile(infoA, infoB) {
		t.Fatal("expected restored a.txt and b.txt to share retained inode")
	}
	gotA, err := os.ReadFile(origPath)
	testutil.FailErr(t, "read restored a.txt", err)
	gotB, err := os.ReadFile(peerPath)
	testutil.FailErr(t, "read restored b.txt", err)
	if string(gotA) != "v1\n" || string(gotB) != "v1\n" {
		t.Fatalf("restored content = (%q, %q), want (\"v1\\n\", \"v1\\n\")", gotA, gotB)
	}

	// Refuses symlink source.
	symLoc := Location{Root: root, Rel: "sym"}
	_, err = Link(LinkRequest{Location: symLoc, Target: "a.txt"})
	testutil.FailErr(t, "create symlink", err)
	if err := HardLink(HardLinkRequest{
		Source:   symLoc,
		Location: Location{Root: retainRoot, Rel: "bad"},
	}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("expected ErrSymlink for symlink source, got %v", err)
	}
}
