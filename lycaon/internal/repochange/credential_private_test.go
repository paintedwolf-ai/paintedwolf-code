package repochange

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func holdStaged(t *testing.T, dir, name, target string) {
	t.Helper()
	staged, err := fseffect.HoldStaged(dir, name, target)
	testutil.FailErr(t, "hold staged entry", err)
	t.Cleanup(staged.Retire)
}

func TestPrivateCredentialEntryKeepsParentIdentity(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	moved := filepath.Join(root, "moved")
	other := t.TempDir()
	for _, dir := range []string{sub, other} {
		testutil.FailErr(t, "create recovery subtree", os.MkdirAll(filepath.Join(dir, ".paintedwolf", "recovery"), 0o700))
	}
	testutil.FailErr(t, "seed mixed overlay", os.WriteFile(filepath.Join(sub, ".paintedwolf", ".env"), nil, 0o600))
	t.Cleanup(HoldPrivateTree(filepath.Join(sub, "private")))
	holdStaged(t, sub, ".staging.env", ".env")
	holdStaged(t, other, "outside.pem", "key.pem")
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
	if privateWatcherNotice(root, "sub/.paintedwolf") {
		t.Fatal("watcher trusted outside recovery-only metadata through a symlink")
	}
	testutil.FailErr(t, "remove sibling in original", os.Remove(filepath.Join(moved, ".paintedwolf", ".env")))
	testutil.FailErr(t, "add outside sibling", os.WriteFile(filepath.Join(other, ".paintedwolf", ".env"), nil, 0o600))
	check(".paintedwolf", false)
	check(".paintedwolf/recovery", true)
	if !privateWatcherNotice(root, "moved/.paintedwolf") || privateCredentialWatch(root, "moved/.paintedwolf") {
		t.Fatal("recovery-only overlay must be watched without publishing its private creation")
	}
}

func TestVerifiedOverlayRootIgnoresReplacement(t *testing.T) {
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
	// Use a dedicated name so staging retention never contaminates a later
	// overlay test that legitimately classifies a replaced .paintedwolf.
	stage := filepath.Join(base, "staged")
	testutil.FailErr(t, "install staged replacement", os.Mkdir(stage, 0o700))
	holdStaged(t, base, "staged", ".paintedwolf")
	if _, err := IsPrivateCredentialDirectory(dir, stage, "."); err == nil {
		t.Fatal("accepted staging hold on a different generation")
	}
}

func TestWatcherPrivateFilterDoesNotFollowOverlayLinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{outside, filepath.Join(root, "owned"), filepath.Join(root, "mixed")} {
		testutil.FailErr(t, "seed recovery-only container", os.MkdirAll(filepath.Join(dir, ".paintedwolf", "recovery"), 0o700))
	}
	testutil.FailErr(t, "seed sibling", os.WriteFile(filepath.Join(root, "mixed", ".paintedwolf", ".env"), nil, 0o600))
	testutil.FailErr(t, "link container", os.Symlink(filepath.Join(outside, ".paintedwolf"), filepath.Join(root, ".paintedwolf")))
	testutil.FailErr(t, "link ancestor", os.Symlink(outside, filepath.Join(root, "redirected")))
	changes := []WorktreeChange{
		{Path: ".paintedwolf", Kind: WorktreeChangeStructural},
		{Path: "redirected/.paintedwolf", Kind: WorktreeChangeStructural},
		{Path: "owned/.paintedwolf", Kind: WorktreeChangeStructural},
		{Path: "mixed/.paintedwolf", Kind: WorktreeChangeStructural},
		{Path: "mixed/.paintedwolf/recovery/.env", Kind: WorktreeChangeContent},
	}
	want := []string{".paintedwolf", "mixed/.paintedwolf", "redirected/.paintedwolf"}
	check := func(paths []string) {
		t.Helper()
		got := slices.Clone(paths)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatal("watcher filter followed a substitution or exposed private recovery entries")
		}
	}
	check(pathsFromChanges(normalizeDebouncedChanges(root, root, changes, SourceWatcher)))
	delivered := 0
	observe := func(_ context.Context, ev Event) {
		if ev.ProjectDir == root {
			check(ev.Paths)
			delivered++
		}
	}
	t.Cleanup(RegisterObserver(observe))
	t.Cleanup(RegisterCredentialObserver(observe))
	for _, bus := range []*eventBus{sharedBus, credentialBus} {
		bus.notify(t.Context(), Event{ProjectDir: root, Source: SourceWatcher, Kind: WorktreeChanged, Changes: slices.Clone(changes)})
	}
	if delivered != 2 {
		t.Fatal("expected both shared and credential-only publication")
	}
}
