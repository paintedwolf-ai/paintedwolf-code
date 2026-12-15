package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCI03PrivateCredentialEntryKeepsParentIdentity(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	moved := filepath.Join(root, "moved")
	other := t.TempDir()
	for _, dir := range []string{sub, other} {
		testutil.FailErr(t, "create recovery subtree", os.MkdirAll(filepath.Join(dir, ".paintedwolf", "recovery"), 0o700))
	}
	testutil.FailErr(t, "seed mixed overlay", os.WriteFile(filepath.Join(sub, ".paintedwolf", ".env"), nil, 0o600))
	t.Cleanup(HoldPrivateTree(filepath.Join(sub, "private")))
	t.Cleanup(fseffect.HoldStagingBeside(sub, ".staging.env"))
	t.Cleanup(fseffect.HoldStagingBeside(other, "outside.pem"))
	parent, err := os.OpenRoot(sub)
	testutil.FailErr(t, "open admitted parent", err)
	defer func() { _ = parent.Close() }()
	check := func(name string, want bool) {
		t.Helper()
		got, err := IsPrivateCredentialEntry(parent, root, "sub/"+name)
		testutil.FailErr(t, "classify child of held parent", err)
		if got != want {
			t.Fatalf("private child %q = %v, want %v", name, got, want)
		}
	}
	check(".paintedwolf", false)
	testutil.FailErr(t, "move held parent", os.Rename(sub, moved))
	testutil.FailErr(t, "redirect public spelling", os.Symlink(other, sub))
	check(".paintedwolf", false)
	check(".staging.env", true)
	check("outside.pem", false)
	check("private", true)
	check("private-other", false)
	if privateCredentialNotice(root, "sub/.paintedwolf") {
		t.Fatal("watcher trusted outside recovery-only metadata through a symlink")
	}
	testutil.FailErr(t, "remove sibling in original", os.Remove(filepath.Join(moved, ".paintedwolf", ".env")))
	testutil.FailErr(t, "add outside sibling", os.WriteFile(filepath.Join(other, ".paintedwolf", ".env"), nil, 0o600))
	check(".paintedwolf", false)
	check(".paintedwolf/recovery", true)
	if !privateCredentialNotice(root, "moved/.paintedwolf") || privateCredentialWatch(root, "moved/.paintedwolf") {
		t.Fatal("recovery-only overlay must be watched without publishing its private creation")
	}
}

func TestCI03VerifiedOverlayRootIgnoresReplacement(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, ".paintedwolf")
	moved := filepath.Join(base, "moved")
	testutil.FailErr(t, "seed original recovery", os.MkdirAll(filepath.Join(root, "recovery"), 0o700))
	testutil.FailErr(t, "seed original sibling", os.WriteFile(filepath.Join(root, ".env"), nil, 0o600))
	dir, err := os.OpenRoot(root)
	testutil.FailErr(t, "open original overlay root", err)
	defer func() { _ = dir.Close() }()
	testutil.FailErr(t, "move verified overlay", os.Rename(root, moved))
	testutil.FailErr(t, "install recovery-only replacement", os.MkdirAll(filepath.Join(root, "recovery"), 0o700))
	for _, target := range []struct{ root, rel string }{{root, "."}, {base, ".paintedwolf"}} {
		private, err := IsPrivateCredentialDirectory(dir, target.root, target.rel)
		testutil.FailErr(t, "classify verified overlay", err)
		if private {
			t.Fatal("replacement would retire credentials in the verified target")
		}
	}
	t.Cleanup(fseffect.HoldStagingBeside(base, ".paintedwolf"))
	if _, err := IsPrivateCredentialDirectory(dir, root, "."); err == nil {
		t.Fatal("accepted staging hold on a different generation")
	}
}
