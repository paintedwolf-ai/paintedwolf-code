package sourcerewind

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

func runStep(f File, before, after sourceledger.RestorableVersion) (fseffect.PublicationState, error) {
	return step{file: f, before: before, after: after}.run(fseffect.StepUntouched)
}

func TestLinkTransitionRemovesAndRestoresRetainedText(t *testing.T) {
	root := t.TempDir()
	text := []byte("missing.txt")
	linked := sourceledger.RestorableVersion{RootID: "r", Path: "link", State: "link", SHA256: textfile.SHA256(text), Content: text}
	absent := sourceledger.RestorableVersion{RootID: "r", Path: "link", State: "absent"}
	if err := os.Symlink(string(text), filepath.Join(root, "link")); err != nil {
		testutil.FailErr(t, "os.Symlink failed", err)
	}
	file := File{RootPath: root}
	if _, err := runStep(file, linked, absent); err != nil {
		testutil.FailErr(t, "transition failed", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatalf("removed link = %v", err)
	}
	if _, err := runStep(file, absent, linked); err != nil {
		testutil.FailErr(t, "transition failed", err)
	}
	if got, err := os.Readlink(filepath.Join(root, "link")); err != nil || got != string(text) {
		t.Fatalf("restored target = %q, %v", got, err)
	}
}

func TestLinkTransitionRefusesTargetOutsideAttachedRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "target")
	text := []byte(outside)
	absent := sourceledger.RestorableVersion{RootID: "r", Path: "link", State: "absent"}
	linked := sourceledger.RestorableVersion{RootID: "r", Path: "link", State: "link", SHA256: textfile.SHA256(text), Content: text}
	if _, err := runStep(File{RootPath: root}, absent, linked); err == nil {
		t.Fatal("rewind accepted an outside link target")
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatalf("outside link appeared: %v", err)
	}
}

func TestRenameRemovalFailureTakesBackTargetOrReportsDiverged(t *testing.T) {
	content := []byte("rename-body\n")
	before := sourceledger.RestorableVersion{
		RootID: "r", Path: "src.txt", State: api.SourceVersionStateContent,
		SHA256: textfile.SHA256(content), Content: content,
	}
	after := sourceledger.RestorableVersion{
		RootID: "r", Path: "dst.txt", State: api.SourceVersionStateContent,
		SHA256: textfile.SHA256(content), Content: content,
	}

	t.Run("takes_back_target_and_reports_not_committed", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "seed src", os.WriteFile(filepath.Join(root, "src.txt"), content, 0o644))
		testHookBetweenWrites = func() {
			testutil.FailErr(t, "mutate src before remove", os.WriteFile(filepath.Join(root, "src.txt"), []byte("external-src\n"), 0o644))
		}
		t.Cleanup(func() { testHookBetweenWrites = nil })

		pub, err := runStep(File{RootPath: root, Mode: 0o644}, before, after)
		if err == nil {
			t.Fatal("transition succeeded despite source changing before removal")
		}
		if pub != fseffect.PublicationNotCommitted {
			t.Fatalf("publication = %v, want PublicationNotCommitted", pub)
		}
		if _, statErr := os.Lstat(filepath.Join(root, "dst.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("target dst.txt was not taken back: %v", statErr)
		}
	})

	t.Run("reports_diverged_with_both_paths_when_takeback_fails", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "seed src", os.WriteFile(filepath.Join(root, "src.txt"), content, 0o644))
		testHookBetweenWrites = func() {
			testutil.FailErr(t, "mutate src", os.WriteFile(filepath.Join(root, "src.txt"), []byte("external-src\n"), 0o644))
			testutil.FailErr(t, "mutate dst", os.WriteFile(filepath.Join(root, "dst.txt"), []byte("external-dst\n"), 0o644))
		}
		t.Cleanup(func() { testHookBetweenWrites = nil })

		pub, err := runStep(File{RootPath: root, Mode: 0o644}, before, after)
		if err == nil {
			t.Fatal("transition succeeded despite both endpoints diverging")
		}
		if pub != fseffect.PublicationUnknown {
			t.Fatalf("publication = %v, want PublicationUnknown", pub)
		}
		if !strings.Contains(err.Error(), "diverged") || !strings.Contains(err.Error(), "src.txt") || !strings.Contains(err.Error(), "dst.txt") {
			t.Fatalf("error = %q, want diverged naming both src.txt and dst.txt", err.Error())
		}
	})
}

// The two names are one entry only on a disk that ignores case, but the order
// of its writes and the result it reports are the same on every disk.
func TestOneEntryRenameIsNotCommittedBeforeItsContentIsWritten(t *testing.T) {
	version := func(path, body string) sourceledger.RestorableVersion {
		return sourceledger.RestorableVersion{RootID: "r", Path: path, State: api.SourceVersionStateContent, SHA256: textfile.SHA256([]byte(body)), Content: []byte(body)}
	}
	before := version("readme.md", "old\n")
	for _, tc := range []struct {
		name         string
		after        sourceledger.RestorableVersion
		failedSyncs  int
		want         fseffect.PublicationState
		wantName     string
		wantContents string
	}{
		{"new content is taken back when the rename is not flushed", version("README.md", "new\n"), 1, fseffect.PublicationNotCommitted, "readme.md", "old\n"},
		{"new content is unsettled when the way back is not flushed", version("README.md", "new\n"), 2, fseffect.PublicationUnknown, "readme.md", "old\n"},
		{"a pure rename is complete although it is not flushed", version("README.md", "old\n"), 1, fseffect.PublicationReplaced, "README.md", "old\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "seed old name", os.WriteFile(filepath.Join(root, "readme.md"), before.Content, 0o600))
			failures := tc.failedSyncs
			renameEntry = func(from, to fseffect.Location, identity string) error {
				if err := fseffect.ReplaceByRelocateGuarded(from, to, identity); err != nil || failures == 0 {
					return err
				}
				failures--
				return &fseffect.PublicationError{Result: fseffect.Result{Publication: fseffect.PublicationReplaced}, Cause: syscall.EIO}
			}
			t.Cleanup(func() { renameEntry = fseffect.ReplaceByRelocateGuarded })
			pub, err := (step{file: File{RootPath: root, Mode: 0o600}, before: before, after: tc.after}).renameThenWrite()
			if pub != tc.want || !errors.Is(err, syscall.EIO) {
				t.Fatalf("rename = (%v, %v), want (%v, %v)", pub, err, tc.want, syscall.EIO)
			}
			entries, err := os.ReadDir(root)
			testutil.FailErr(t, "list folder", err)
			if len(entries) != 1 || entries[0].Name() != tc.wantName {
				t.Fatalf("folder lists %v, want only %s", entries, tc.wantName)
			}
			got, err := os.ReadFile(filepath.Join(root, tc.wantName))
			testutil.FailErr(t, "read file", err)
			if string(got) != tc.wantContents {
				t.Fatalf("%s = %q, want %q", tc.wantName, got, tc.wantContents)
			}
		})
	}
}

func TestOneEntryRenameLeavesAFileSavedMeanwhile(t *testing.T) {
	version := func(path, body string) sourceledger.RestorableVersion {
		return sourceledger.RestorableVersion{RootID: "r", Path: path, State: api.SourceVersionStateContent, SHA256: textfile.SHA256([]byte(body)), Content: []byte(body)}
	}
	// save replaces the entry, as editors do, so its identity changes too.
	save := func(t *testing.T, root, name, body string) {
		t.Helper()
		staged := filepath.Join(t.TempDir(), "staged")
		testutil.FailErr(t, "stage save", os.WriteFile(staged, []byte(body), 0o600))
		testutil.FailErr(t, "save", os.Rename(staged, filepath.Join(root, name)))
	}
	for _, tc := range []struct {
		name       string
		arrange    func(t *testing.T, root string)
		want       fseffect.PublicationState
		file, body string
	}{
		{"before the content check", func(t *testing.T, root string) {
			save(t, root, "readme.md", "theirs")
		}, fseffect.PublicationNotCommitted, "readme.md", "theirs"},
		{"between the content check and the rename", func(t *testing.T, root string) {
			renameEntry = func(from, to fseffect.Location, identity string) error {
				save(t, root, "readme.md", "theirs")
				return fseffect.ReplaceByRelocateGuarded(from, to, identity)
			}
		}, fseffect.PublicationNotCommitted, "readme.md", "theirs"},
		{"between the rename and the new content", func(t *testing.T, root string) {
			testHookBetweenWrites = func() { save(t, root, "README.md", "theirs") }
		}, fseffect.PublicationUnknown, "README.md", "theirs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			before, after := version("readme.md", "old"), version("README.md", "new")
			testutil.FailErr(t, "seed old name", os.WriteFile(filepath.Join(root, "readme.md"), before.Content, 0o600))
			t.Cleanup(func() { renameEntry, testHookBetweenWrites = fseffect.ReplaceByRelocateGuarded, nil })
			tc.arrange(t, root)
			pub, err := (step{file: File{RootPath: root, Mode: 0o600}, before: before, after: after}).renameThenWrite()
			if err == nil || pub != tc.want {
				t.Fatalf("rename = (%v, %v), want (%v, an error)", pub, err, tc.want)
			}
			entries, err := os.ReadDir(root)
			testutil.FailErr(t, "list folder", err)
			got, readErr := os.ReadFile(filepath.Join(root, tc.file))
			testutil.FailErr(t, "read saved file", readErr)
			if len(entries) != 1 || entries[0].Name() != tc.file || string(got) != tc.body {
				t.Fatalf("folder lists %v with %q, want only %s with %q", entries, got, tc.file, tc.body)
			}
		})
	}
}

func TestOneEntryRenameRefusesALinkedFolder(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	body := []byte("body")
	testutil.FailErr(t, "seed outside file", os.WriteFile(filepath.Join(outside, "readme.md"), body, 0o600))
	testutil.FailErr(t, "link folder", os.Symlink("inside", filepath.Join(root, "linked")))
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "inside"), 0o700))
	testutil.FailErr(t, "seed inside file", os.WriteFile(filepath.Join(root, "inside", "readme.md"), body, 0o600))
	testutil.FailErr(t, "link outside folder", os.Symlink(outside, filepath.Join(root, "away")))
	for _, folder := range []string{"linked", "away"} {
		before := sourceledger.RestorableVersion{RootID: "r", Path: folder + "/readme.md", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(body), Content: body}
		pub, err := (step{file: File{RootPath: root}, before: before}).rename(before, folder+"/README.md")
		if err == nil || pub != fseffect.PublicationNotCommitted {
			t.Fatalf("rename through %s = (%v, %v), want a refusal", folder, pub, err)
		}
		entries, err := os.ReadDir(filepath.Join(root, folder))
		testutil.FailErr(t, "list linked folder", err)
		if len(entries) != 1 || entries[0].Name() != "readme.md" {
			t.Fatalf("folder behind %s lists %v, want readme.md", folder, entries)
		}
	}
}

func TestHardLinkedCaseVariantsTakeOrdinaryPathAndRefuseExistingTarget(t *testing.T) {
	root := t.TempDir()
	body := []byte("shared-inode\n")
	sha := textfile.SHA256(body)
	lower := filepath.Join(root, "readme.md")
	upper := filepath.Join(root, "README.md")
	testutil.FailErr(t, "seed lower", os.WriteFile(lower, body, 0o600))
	if err := os.Link(lower, upper); err != nil {
		// Case-insensitive filesystems return EEXIST when hard-linking two case variants.
		t.Skipf("filesystem does not allow distinct case-variant hard links: %v", err)
	}
	before := sourceledger.RestorableVersion{RootID: "r", Path: "readme.md", State: api.SourceVersionStateContent, SHA256: sha, Content: body}
	after := sourceledger.RestorableVersion{RootID: "r", Path: "README.md", State: api.SourceVersionStateContent, SHA256: sha, Content: body}
	file := File{RootPath: root, Expected: before, Target: after, Mode: 0o600}

	pub, err := runStep(file, before, after)
	if err == nil || pub != fseffect.PublicationNotCommitted {
		t.Fatalf("hard-linked case-variant transition = (%v, %v), want (PublicationNotCommitted, err)", pub, err)
	}
}
