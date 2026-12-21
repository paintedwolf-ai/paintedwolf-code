// Package fixturebuild prepares the Go images shared by the Linux launch tests.
package fixturebuild

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// LaunchTag makes the bootstrap read the layout beside its executable.
const LaunchTag = "-tags=launchfixture"

// Build runs from the launchguard directory in both the suite and cache preparation.
func Build(dir string) error {
	if err := build(filepath.Join(dir, "pw-launch"), LaunchTag, "github.com/lycaon/lycaon/cmd/pw-launch"); err != nil {
		return err
	}
	if err := build(dir+string(filepath.Separator),
		"github.com/lycaon/lycaon/cmd/pw-launch-entry",
		"github.com/lycaon/lycaon/cmd/pw-vault-identity",
		"./testdata/bwrapshim",
		"./testdata/blobcommit",
	); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(dir, "bwrapshim"), filepath.Join(dir, "bwrap")); err != nil {
		return err
	}
	return build(filepath.Join(dir, "painted-wolf-code"), "-tags=paintedwolf_release", "./testdata/protecteddesktop")
}

func build(output string, args ...string) error {
	// The cache job and each verification snapshot have different absolute paths.
	cmd := exec.Command("go", append([]string{"build", "-trimpath", "-o", output}, args...)...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build %v: %w\n%s", args, err, out)
	}
	return nil
}
