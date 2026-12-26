//go:build linux

package fuselinux_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/fuselinux"
	"github.com/lycaon/lycaon/internal/testutil"
)

func failsWithoutRefusing(t *testing.T) func(error) {
	return func(err error) {
		t.Helper()
		if err == nil || errors.Is(err, adapter.ErrRefused) {
			t.Fatalf("a failed step must be an error and no refusal: %v", err)
		}
	}
}

func TestProbeRunningOutOfDescriptorsIsNoRefusal(t *testing.T) {
	failing, err := exec.LookPath("false")
	testutil.FailErr(t, "find a helper that fails", err)
	adp := fuselinux.New(fuselinux.Config{FusermountBin: failing, ConfinementCheckFn: confinementVerified})
	dir := t.TempDir()
	adaptertest.ProbeWithoutDescriptors(t, func() error {
		_, err := adp.Probe(t.Context(), adapter.ProbeConfig{RuntimeDir: dir})
		return err
	}, failsWithoutRefusing(t))
}

func TestOnlyACheckedConditionRefusesTheProbe(t *testing.T) {
	broken := errors.New("input/output error")
	dir := t.TempDir()
	occupied := filepath.Join(dir, "occupied")
	testutil.FailErr(t, "write a file where the folder goes", os.WriteFile(occupied, nil, 0o600))
	notExecutable := occupied
	circle := filepath.Join(dir, "circle")
	testutil.FailErr(t, "link in a circle", os.Symlink("circle", circle))
	for name, c := range map[string]struct {
		cfg     fuselinux.Config
		runtime string
		refused bool
	}{
		"other system":          {cfg: fuselinux.Config{HostOS: "plan9", ConfinementCheckFn: confinementVerified}, refused: true},
		"no confinement check":  {refused: true},
		"confinement not asked": {cfg: fuselinux.Config{ConfinementCheckFn: func(context.Context, adapter.ProbeConfig) error { return broken }}},
		"helper missing":        {cfg: fuselinux.Config{FusermountBin: filepath.Join(dir, "missing"), ConfinementCheckFn: confinementVerified}, refused: true},
		"helper not executable": {cfg: fuselinux.Config{FusermountBin: notExecutable, ConfinementCheckFn: confinementVerified}, refused: true},
		"helper not read":       {cfg: fuselinux.Config{FusermountBin: circle, ConfinementCheckFn: confinementVerified}},
		"no folder":             {cfg: fuselinux.Config{ConfinementCheckFn: confinementVerified}, runtime: occupied},
		"view not verified": {cfg: fuselinux.Config{ConfinementCheckFn: confinementVerified, ConfinementVerifyFn: func(context.Context, *adapter.PreparedView) error {
			return broken
		}}},
		"view not confined": {refused: true, cfg: fuselinux.Config{ConfinementCheckFn: confinementVerified, ConfinementVerifyFn: func(context.Context, *adapter.PreparedView) error {
			return adapter.ErrRefused
		}}},
		"device missing":  {cfg: fuselinux.Config{FuseDevicePath: filepath.Join(dir, "missing"), ConfinementCheckFn: confinementVerified}, refused: true},
		"device not read": {cfg: fuselinux.Config{FuseDevicePath: circle, ConfinementCheckFn: confinementVerified}},
		"mount failed":    {cfg: fuselinux.Config{ConfinementCheckFn: confinementVerified, MountHookForTest: func(_, _, _ string) error { return broken }}},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := c.runtime
			if runtime == "" {
				runtime = t.TempDir()
			}
			_, err := fuselinux.New(c.cfg).Probe(t.Context(), adapter.ProbeConfig{RuntimeDir: runtime})
			if err == nil || errors.Is(err, adapter.ErrRefused) != c.refused {
				t.Fatalf("refused want %v: %v", c.refused, err)
			}
		})
	}
}

func TestPrepareRefusesUnsupportedPlatformAndMissingDirectories(t *testing.T) {
	if _, err := fuselinux.New(fuselinux.Config{HostOS: "darwin"}).Prepare(t.Context(), adapter.PrepareRequest{}); !errors.Is(err, adapter.ErrRefused) {
		t.Fatalf("Prepare on darwin err = %v, want ErrRefused", err)
	}
	if _, err := fuselinux.New(fuselinux.Config{HostOS: "linux"}).Prepare(t.Context(), adapter.PrepareRequest{}); !errors.Is(err, adapter.ErrRefused) {
		t.Fatalf("Prepare with empty dirs err = %v, want ErrRefused", err)
	}
}
