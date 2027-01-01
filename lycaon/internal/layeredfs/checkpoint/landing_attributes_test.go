//go:build linux || darwin

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestLandingDetectsAttributeChangeAfterPreview(t *testing.T) {
	primary := seedProject(t, map[string]string{"a": "base"})
	promoter, preview := previewAfterLinking(t, primary, []workerEdit{{"a", "worker"}}, func() {})
	path := filepath.Join(primary, "a")
	testutil.FailErr(t, "change attribute", unix.Lsetxattr(path, "user.after", []byte("person"), 0))
	_, err := promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
	if !errors.Is(err, ErrStalePreviewTargetChanged) {
		t.Fatalf("expected stale preview, got %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "base" {
		t.Fatalf("project changed: %q, %v", body, err)
	}
}

func TestLandingPreservesAttributesMissingFromCheckpoint(t *testing.T) {
	primary := seedProject(t, map[string]string{"a": "base"})
	path := filepath.Join(primary, "a")
	values := map[string]string{"user.first": "person", "user.empty": ""}
	promoter, preview := previewAfterLinking(t, primary, []workerEdit{{"a", "worker"}}, func() {
		for key, val := range values {
			testutil.FailErr(t, "set "+key, unix.Lsetxattr(path, key, []byte(val), 0))
		}
	})
	_, err := promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
	testutil.FailErr(t, "land", err)
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "worker" {
		t.Fatalf("content: %q, %v", body, err)
	}
	for key, val := range values {
		buf := make([]byte, 32)
		n, err := unix.Lgetxattr(path, key, buf)
		if err != nil || string(buf[:n]) != val {
			t.Errorf("lost %s: size %d, %v", key, n, err)
		}
	}
}

// What each side gave a file that both added is kept, unless they gave it two values for one thing.
func TestAddedFileKeepsTheAttributesOfBothSides(t *testing.T) {
	const name = "user.given"
	for project, given := range map[string]string{"another attribute": "user.other", "the same attribute": name} {
		for _, value := range []string{"worker", "person"} {
			t.Run(project+"/"+value, func(t *testing.T) {
				primary := seedProject(t, nil)
				file := filepath.Join(primary, "a")
				core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
				testutil.FailErr(t, "new core", err)
				t.Cleanup(func() { _ = core.ReleaseView() })
				_, err = core.WriteFile(inPrimary("a"), []byte("added"), 0o640)
				testutil.FailErr(t, "worker adds", err)
				testutil.FailErr(t, "worker attribute", core.SetXattr(inPrimary("a"), name, []byte("worker"), false))
				promoter, preview := previewView(t, core, primary, func() {
					testutil.FailErr(t, "project adds", os.WriteFile(file, []byte("added"), 0o640))
					testutil.FailErr(t, "project attribute", unix.Lsetxattr(file, given, []byte(value), 0))
				})
				if given == name && value != "worker" {
					if len(preview.Conflicts) != 1 || preview.Conflicts[0].Cause != CauseAttributesOverlap {
						t.Fatalf("conflicts = %+v, want the attribute", preview.Conflicts)
					}
					return
				}
				if len(preview.Conflicts) != 0 {
					t.Fatalf("conflicts = %+v, want none", preview.Conflicts)
				}
				_, err = promoteAndCommit(t, promoter, ApplyRequest{Preview: preview})
				testutil.FailErr(t, "land", err)
				for key, want := range map[string]string{name: "worker", given: value} {
					buf := make([]byte, 32)
					n, err := unix.Lgetxattr(file, key, buf)
					if err != nil || string(buf[:n]) != want {
						t.Errorf("%s = %q, %v, want %q", key, buf[:max(n, 0)], err, want)
					}
				}
			})
		}
	}
}
