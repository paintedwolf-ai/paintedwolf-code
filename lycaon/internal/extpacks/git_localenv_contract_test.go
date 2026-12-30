package extpacks

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestExtpacksInstallDoesNotRunHooks(t *testing.T) {
	origin := t.TempDir()
	gittest.Init(t, origin)
	testutil.FailErr(t, "write readme", os.WriteFile(filepath.Join(origin, "README.md"), []byte("pack\n"), 0o644))
	gittest.CommitAll(t, origin, "init")

	// Place post-checkout hooks on the destination side via both GIT_TEMPLATE_DIR
	// and global core.hooksPath so removing either neutralization runs the hook
	// when git clone populates the destination checkout.
	sentinelDir := t.TempDir()
	templateSentinel := filepath.Join(sentinelDir, "template-hook-ran")
	templateHooks := filepath.Join(t.TempDir(), "hooks")
	testutil.FailErr(t, "mkdir template hooks", os.MkdirAll(templateHooks, 0o755))
	testutil.FailErr(t, "write template hook", os.WriteFile(
		filepath.Join(templateHooks, "post-checkout"),
		[]byte("#!/bin/sh\necho ran > "+templateSentinel+"\n"),
		0o755,
	))
	t.Setenv("GIT_TEMPLATE_DIR", filepath.Dir(templateHooks))

	configSentinel := filepath.Join(sentinelDir, "config-hook-ran")
	configHooks := filepath.Join(t.TempDir(), "hooks")
	testutil.FailErr(t, "mkdir config hooks", os.MkdirAll(configHooks, 0o755))
	testutil.FailErr(t, "write config hook", os.WriteFile(
		filepath.Join(configHooks, "post-checkout"),
		[]byte("#!/bin/sh\necho ran > "+configSentinel+"\n"),
		0o755,
	))
	globalConfig := filepath.Join(t.TempDir(), "gitconfig")
	testutil.FailErr(t, "write global gitconfig", os.WriteFile(
		globalConfig,
		[]byte("[core]\n\thooksPath = "+configHooks+"\n"),
		0o600,
	))
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)

	dest := filepath.Join(t.TempDir(), "clone")
	if err := gitClone(context.Background(), origin, dest, "HEAD"); err != nil {
		t.Fatalf("gitClone: %v", err)
	}
	if _, err := os.Stat(templateSentinel); !os.IsNotExist(err) {
		t.Fatal("destination template post-checkout hook ran during pack clone")
	}
	if _, err := os.Stat(configSentinel); !os.IsNotExist(err) {
		t.Fatal("global core.hooksPath post-checkout hook ran during pack clone")
	}
}
