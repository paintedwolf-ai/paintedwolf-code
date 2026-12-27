package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCredentialOverlayRecoveryExclusionAndMixedSibling(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := attachCredentialRoot(t, files)
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	overlay := filepath.Join(root, ".paintedwolf")
	recovery := filepath.Join(overlay, "recovery")
	testutil.FailErr(t, "create recovery tree", os.MkdirAll(recovery, 0o700))
	testutil.FailErr(t, "seed private candidate", os.WriteFile(filepath.Join(recovery, ".env"), []byte("KEY=private-recovery-4121\n"), 0o600))
	testutil.FailErr(t, "baseline with recovery only", awaitCredentials(t.Context(), files))
	if got := rootCounters(files, "proj-1", "r1"); got.TotalDirectories != 2 || got.TotalCandidateOpens != 0 {
		t.Fatalf("recovery-only discovery visited %d dirs and opened %d candidates", got.TotalDirectories, got.TotalCandidateOpens)
	}
	testutil.FailErr(t, "add ordinary sibling", os.WriteFile(filepath.Join(overlay, ".env"), []byte("KEY=mixed-overlay-8131\n"), 0o600))
	testutil.FailErr(t, "reconcile mixed overlay", awaitCredentials(t.Context(), files))
	if got := rootCounters(files, "proj-1", "r1"); got.TotalCandidateOpens != 1 {
		t.Fatalf("mixed overlay opened %d candidates, want one", got.TotalCandidateOpens)
	}
	if active := activeCredentialSecrets(files, "proj-1"); !active["mixed-overlay-8131"] || active["private-recovery-4121"] {
		t.Fatal("mixed overlay did not preserve the private recovery boundary")
	}
}

// Private recovery copies stay out while ordinary siblings come and go, however
// the container that holds them appeared.
func TestCredentialOverlaySiblingLifecycle(t *testing.T) {
	for _, tc := range []struct{ name, parent, moved string }{
		{"baseline", "", ""},
		{"new container", "", ".paintedwolf"},
		{"moved tree", "new", "new"},
		{"under a nested checkout", "nested", "nested/.paintedwolf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := credentialFilesFixture(t)
			root := attachCredentialRoot(t, files)
			t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
			incoming := t.TempDir()
			if tc.parent == "nested" {
				testutil.FailErr(t, "create nested checkout", os.MkdirAll(filepath.Join(root, "nested", ".git"), 0o700))
			}
			home := root
			if tc.moved != "" {
				home = incoming
			}
			recovery := filepath.Join(home, tc.parent, ".paintedwolf", "recovery")
			testutil.FailErr(t, "prepare private tree", os.MkdirAll(recovery, 0o700))
			testutil.FailErr(t, "prepare private candidate", os.WriteFile(filepath.Join(recovery, ".env"), []byte("TOKEN=private-overlay-3111\n"), 0o600))
			testutil.FailErr(t, "first read", awaitCredentials(t.Context(), files))
			if tc.moved != "" {
				testutil.FailErr(t, "move private tree in", os.Rename(filepath.Join(incoming, tc.moved), filepath.Join(root, tc.moved)))
				testutil.FailErr(t, "admit after the move", awaitCredentials(t.Context(), files))
			}
			candidate, live := filepath.Join(incoming, "candidate"), filepath.Join(root, tc.parent, ".paintedwolf", ".env")
			testutil.FailErr(t, "prepare ordinary candidate", os.WriteFile(candidate, []byte("TOKEN=ordinary-overlay-4111\n"), 0o600))
			for _, add := range []bool{true, false} {
				from, to := candidate, live
				if !add {
					from, to = to, from
				}
				testutil.FailErr(t, "move ordinary sibling", os.Rename(from, to))
				testutil.FailErr(t, "admit after the sibling moved", awaitCredentials(t.Context(), files))
				if active := activeCredentialSecrets(files, "proj-1"); active["private-overlay-3111"] || active["ordinary-overlay-4111"] != add {
					t.Fatalf("wrong private exclusion or sibling state after add=%v", add)
				}
			}
		})
	}
}
