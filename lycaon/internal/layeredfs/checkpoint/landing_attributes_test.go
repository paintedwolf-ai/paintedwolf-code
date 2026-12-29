//go:build linux || darwin

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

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
