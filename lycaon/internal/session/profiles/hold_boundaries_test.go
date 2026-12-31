package profiles

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMergePostureOverlayBoundaries(t *testing.T) {
	base := &PostureRegistry{
		entries: map[api.SessionPosture]PostureSpec{
			api.SessionPostureBuild: {},
		},
	}

	// Negative / absent: empty projectDir or missing postures.yaml returns base unchanged.
	got, err := loadPostureOverlaysOn(base, "")
	testutil.FailErr(t, "empty projectDir", err)
	if got != base {
		t.Fatal("expected base registry for empty projectDir")
	}

	proj := t.TempDir()
	got, err = loadPostureOverlaysOn(base, proj)
	testutil.FailErr(t, "absent postures.yaml", err)
	if got != base {
		t.Fatal("expected base registry when postures.yaml absent")
	}

	// Negative: postures.yaml as a directory is safely ignored (returns base).
	posturesPath := filepath.Join(proj, settingsoverlay.DirName(), "postures.yaml")
	testutil.FailErr(t, "mkdir postures.yaml dir", os.MkdirAll(posturesPath, 0o755))
	got, err = loadPostureOverlaysOn(base, proj)
	testutil.FailErr(t, "directory postures.yaml", err)
	if got != base {
		t.Fatal("expected base registry when postures.yaml is a directory")
	}
	testutil.FailErr(t, "remove postures.yaml dir", os.RemoveAll(posturesPath))

	// Negative: unknown posture ID in postures.yaml is rejected.
	testutil.FailErr(t, "write unknown posture", os.WriteFile(posturesPath, []byte("postures:\n  bogus_posture:\n    command_effects: []\n"), 0o644))
	if _, err := loadPostureOverlaysOn(base, proj); err == nil {
		t.Fatal("posture overlay accepted unknown posture ID")
	}

	// Positive: valid overlay merges cleanly into a new registry copy.
	testutil.FailErr(t, "write valid posture", os.WriteFile(posturesPath, []byte("postures:\n  build:\n    command_effects: []\n"), 0o644))
	merged, err := loadPostureOverlaysOn(base, proj)
	testutil.FailErr(t, "merge valid overlay", err)
	if merged == nil || merged == base {
		t.Fatal("expected cloned merged PostureRegistry")
	}
}
