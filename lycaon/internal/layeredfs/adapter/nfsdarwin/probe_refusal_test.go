//go:build darwin

package nfsdarwin_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/nfsdarwin"
	"github.com/lycaon/lycaon/internal/testutil"
)

func confined(context.Context, adapter.ProbeConfig) error { return nil }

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
	adp := nfsdarwin.New(nfsdarwin.Config{MountNFSBin: failing, ConfinementCheckFn: confined})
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
		cfg     nfsdarwin.Config
		runtime string
		refused bool
	}{
		"other system":          {cfg: nfsdarwin.Config{HostOS: "plan9", ConfinementCheckFn: confined}, refused: true},
		"no confinement check":  {refused: true},
		"confinement not asked": {cfg: nfsdarwin.Config{ConfinementCheckFn: func(context.Context, adapter.ProbeConfig) error { return broken }}},
		"helper missing":        {cfg: nfsdarwin.Config{MountNFSBin: filepath.Join(dir, "missing"), ConfinementCheckFn: confined}, refused: true},
		"helper not executable": {cfg: nfsdarwin.Config{MountNFSBin: notExecutable, ConfinementCheckFn: confined}, refused: true},
		"helper not read":       {cfg: nfsdarwin.Config{MountNFSBin: circle, ConfinementCheckFn: confined}},
		"no folder":             {cfg: nfsdarwin.Config{ConfinementCheckFn: confined}, runtime: occupied},
		"view not verified": {cfg: nfsdarwin.Config{ConfinementCheckFn: confined, ConfinementVerifyFn: func(context.Context, *adapter.PreparedView) error {
			return broken
		}}},
		"view not confined": {refused: true, cfg: nfsdarwin.Config{ConfinementCheckFn: confined, ConfinementVerifyFn: func(context.Context, *adapter.PreparedView) error {
			return adapter.ErrRefused
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := c.runtime
			if runtime == "" {
				runtime = t.TempDir()
			}
			_, err := nfsdarwin.New(c.cfg).Probe(t.Context(), adapter.ProbeConfig{RuntimeDir: runtime})
			if err == nil || errors.Is(err, adapter.ErrRefused) != c.refused {
				t.Fatalf("refused want %v: %v", c.refused, err)
			}
		})
	}
}
