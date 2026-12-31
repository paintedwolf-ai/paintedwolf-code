package sourcerewind

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLinkTransitionRemovesAndRestoresRetainedText(t *testing.T) {
	root := t.TempDir()
	text := []byte("missing.txt")
	linked := sourceledger.RestorableVersion{RootID: "r", Path: "link", State: "link", SHA256: textfile.SHA256(text), Content: text}
	absent := sourceledger.RestorableVersion{RootID: "r", Path: "link", State: "absent"}
	if err := os.Symlink(string(text), filepath.Join(root, "link")); err != nil {
		testutil.FailErr(t, "os.Symlink failed", err)
	}
	file := File{RootPath: root}
	if _, err := transition(file, linked, absent); err != nil {
		testutil.FailErr(t, "transition failed", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatalf("removed link = %v", err)
	}
	if _, err := transition(file, absent, linked); err != nil {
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
	if _, err := transition(File{RootPath: root}, absent, linked); err == nil {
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
		testHookBeforeRenameRemove = func() {
			testutil.FailErr(t, "mutate src before remove", os.WriteFile(filepath.Join(root, "src.txt"), []byte("external-src\n"), 0o644))
		}
		t.Cleanup(func() { testHookBeforeRenameRemove = nil })

		pub, err := transition(File{RootPath: root, Mode: 0o644}, before, after)
		if err == nil {
			t.Fatal("transition succeeded despite source changing before removal")
		}
		if pub == nil || *pub != fseffect.PublicationNotCommitted {
			t.Fatalf("publication = %v, want PublicationNotCommitted", pub)
		}
		if _, statErr := os.Lstat(filepath.Join(root, "dst.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("target dst.txt was not taken back: %v", statErr)
		}
	})

	t.Run("reports_diverged_with_both_paths_when_takeback_fails", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "seed src", os.WriteFile(filepath.Join(root, "src.txt"), content, 0o644))
		testHookBeforeRenameRemove = func() {
			testutil.FailErr(t, "mutate src", os.WriteFile(filepath.Join(root, "src.txt"), []byte("external-src\n"), 0o644))
			testutil.FailErr(t, "mutate dst", os.WriteFile(filepath.Join(root, "dst.txt"), []byte("external-dst\n"), 0o644))
		}
		t.Cleanup(func() { testHookBeforeRenameRemove = nil })

		pub, err := transition(File{RootPath: root, Mode: 0o644}, before, after)
		if err == nil {
			t.Fatal("transition succeeded despite both endpoints diverging")
		}
		if pub == nil || *pub != fseffect.PublicationUnknown {
			t.Fatalf("publication = %v, want PublicationUnknown", pub)
		}
		if !strings.Contains(err.Error(), "diverged") || !strings.Contains(err.Error(), "src.txt") || !strings.Contains(err.Error(), "dst.txt") {
			t.Fatalf("error = %q, want diverged naming both src.txt and dst.txt", err.Error())
		}
	})
}

func TestCaseOnlyRenameRecoveryAndVerification(t *testing.T) {
	root := t.TempDir()
	body := []byte("hello\n")
	sha := textfile.SHA256(body)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "README.md"), body, 0o600))
	before := sourceledger.RestorableVersion{RootID: "r", Path: "readme.md", State: api.SourceVersionStateContent, SHA256: sha, Content: body}
	after := sourceledger.RestorableVersion{RootID: "r", Path: "README.md", State: api.SourceVersionStateContent, SHA256: sha, Content: body}
	file := File{RootPath: root, Expected: before, Target: after, Mode: 0o600}

	// Verify exactEntryExists distinguishes case even on case-insensitive filesystems.
	existsLower, err := exactEntryExists(root, "readme.md")
	testutil.FailErr(t, "exactEntryExists lower", err)
	existsUpper, err := exactEntryExists(root, "README.md")
	testutil.FailErr(t, "exactEntryExists upper", err)
	if existsLower || !existsUpper {
		t.Fatalf("exactEntryExists(lower=%v, upper=%v), want (false, true)", existsLower, existsUpper)
	}

	// matchEffectResult and Operation.Verify must succeed when README.md is present and readme.md is absent.
	if err := matchEffectResult(file, before, after); err != nil {
		t.Fatalf("matchEffectResult after case-only rename = %v", err)
	}
	op := &Operation{Files: []File{file}}
	if err := op.Verify(); err != nil {
		t.Fatalf("Operation.Verify after case-only rename = %v", err)
	}
	pub, err := transition(file, after, before)
	if err != nil {
		t.Fatalf("reverse case-only transition = %v", err)
	}
	if pub == nil || !pub.Committed() {
		t.Fatalf("reverse case-only transition publication = %v, want committed", pub)
	}
	existsLower, err = exactEntryExists(root, "readme.md")
	testutil.FailErr(t, "exactEntryExists lower after reverse", err)
	if !existsLower {
		t.Fatal("expected readme.md after reverse case-only transition")
	}

	// renameCaseOnly must rename through os.Root, return PublicationDurable, and refuse escaped parent symlinks.
	pub, err = renameCaseOnly(root, "readme.md", "README.md")
	if err != nil || pub == nil || *pub != fseffect.PublicationDurable {
		t.Fatalf("renameCaseOnly = (%v, %v), want (PublicationDurable, nil)", pub, err)
	}
	outside := t.TempDir()
	testutil.FailErr(t, "seed outside", os.WriteFile(filepath.Join(outside, "File.txt"), body, 0o600))
	testutil.FailErr(t, "symlink parent", os.Symlink(outside, filepath.Join(root, "linked")))
	pub, err = renameCaseOnly(root, "linked/File.txt", "linked/file.txt")
	if err == nil || pub == nil || *pub != fseffect.PublicationNotCommitted {
		t.Fatalf("renameCaseOnly through symlinked parent = (%v, %v), want (PublicationNotCommitted, err)", pub, err)
	}
	if _, statErr := os.Lstat(filepath.Join(outside, "File.txt")); statErr != nil {
		t.Fatalf("outside File.txt was unexpectedly modified: %v", statErr)
	}
}

func TestCaseOnlyRenameWithContentChangeForwardAndBack(t *testing.T) {
	root := t.TempDir()
	beforeBody := []byte("old-content\n")
	afterBody := []byte("new-content\n")
	before := sourceledger.RestorableVersion{
		RootID: "r", Path: "readme.md", State: api.SourceVersionStateContent,
		SHA256: textfile.SHA256(beforeBody), Content: beforeBody,
	}
	after := sourceledger.RestorableVersion{
		RootID: "r", Path: "README.md", State: api.SourceVersionStateContent,
		SHA256: textfile.SHA256(afterBody), Content: afterBody,
	}
	file := File{RootPath: root, Expected: before, Target: after, Mode: 0o600}
	testutil.FailErr(t, "seed readme.md", os.WriteFile(filepath.Join(root, "readme.md"), beforeBody, 0o600))

	// Forward: rename readme.md -> README.md AND update content to afterBody.
	pub, err := transition(file, before, after)
	if err != nil || pub == nil || !pub.Committed() {
		t.Fatalf("forward case+content transition = (%v, %v), want committed", pub, err)
	}
	got, err := os.ReadFile(filepath.Join(root, "README.md"))
	testutil.FailErr(t, "read README.md", err)
	if string(got) != string(afterBody) {
		t.Fatalf("README.md = %q, want %q", got, afterBody)
	}
	if err := matchEffectResult(file, before, after); err != nil {
		t.Fatalf("matchEffectResult forward = %v", err)
	}

	// Backward: rename README.md -> readme.md AND restore content to beforeBody.
	pub, err = transition(file, after, before)
	if err != nil || pub == nil || !pub.Committed() {
		t.Fatalf("backward case+content transition = (%v, %v), want committed", pub, err)
	}
	got, err = os.ReadFile(filepath.Join(root, "readme.md"))
	testutil.FailErr(t, "read readme.md", err)
	if string(got) != string(beforeBody) {
		t.Fatalf("readme.md = %q, want %q", got, beforeBody)
	}
	if err := matchEffectBefore(file, before, after); err != nil {
		t.Fatalf("matchEffectBefore backward = %v", err)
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

	pub, err := transition(file, before, after)
	if err == nil || pub == nil || *pub != fseffect.PublicationNotCommitted {
		t.Fatalf("hard-linked case-variant transition = (%v, %v), want (PublicationNotCommitted, err)", pub, err)
	}
}
