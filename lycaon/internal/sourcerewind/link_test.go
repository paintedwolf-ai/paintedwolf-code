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
		if pub == nil || *pub != fseffect.PublicationNotCommitted {
			t.Fatalf("publication = %v, want PublicationNotCommitted", pub)
		}
		if !strings.Contains(err.Error(), "diverged") || !strings.Contains(err.Error(), "src.txt") || !strings.Contains(err.Error(), "dst.txt") {
			t.Fatalf("error = %q, want diverged naming both src.txt and dst.txt", err.Error())
		}
	})
}
