//go:build !windows

package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/editoroutbox"
	"github.com/lycaon/lycaon/internal/historyretention"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecoveryCaptureDoesNotPublishWithoutReadableDurablePayloads(t *testing.T) {
	t.Parallel()
	for _, relative := range []string{historyretention.PolicyFilename, editoroutbox.Directory()} {
		t.Run(relative, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			database := testdbfixture.OpenPath(t, filepath.Join(root, storeRelPath))
			want := []byte("retained user work")
			path := relative
			if relative == editoroutbox.Directory() {
				path, want = SeedEditorOutbox(t, root)
			}
			payload := filepath.Join(root, path)
			testutil.FailErr(t, "seed readable durable payload", os.WriteFile(payload, want, 0600))
			testutil.FailErr(t, "deny read permission", os.Chmod(payload, 0))
			t.Cleanup(func() { _ = os.Chmod(payload, 0o600) })
			destination := filepath.Join(root, "snapshot")
			_, _, err := captureRecoveryDirectory(t.Context(), CreateOpts{ConfigDir: root, SQLDB: database, SchemaUserVersion: db.SchemaVersion}, destination)
			if os.Geteuid() == 0 {
				testutil.FailErr(t, "privileged process can read the retained payload", err)
			} else {
				if !errors.Is(err, os.ErrPermission) {
					t.Fatalf("unreadable payload capture error = %v", err)
				}
				if _, err := os.Stat(destination); !os.IsNotExist(err) {
					t.Fatalf("unreadable payload left a publishable recovery: %v", err)
				}
			}
			testutil.FailErr(t, "restore original permissions", os.Chmod(payload, 0o600))
			got, err := os.ReadFile(payload)
			testutil.FailErr(t, "read retained original work", err)
			if string(got) != string(want) {
				t.Fatal("failed capture changed the retained payload")
			}
		})
	}
}
