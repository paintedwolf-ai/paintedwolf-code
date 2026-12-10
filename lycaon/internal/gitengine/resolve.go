package gitengine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostos"
)

func resolve() (installation, error) {
	layout, err := PinnedLayout()
	if err != nil {
		return installation{}, err
	}
	bin := ""
	if path := strings.TrimSpace(os.Getenv(EnvGitBinary)); path != "" && testEnvArmed() && isExecutable(path, hostos.Host{}.Conventions()) {
		bin = path
	}
	if bin == "" {
		bin = BundledBinary(configlayout.EngineRoot())
	}
	if bin == "" {
		return installation{}, &UnavailableError{Reason: "missing"}
	}
	if err := assertPinnedVersion(bin); err != nil {
		return installation{}, err
	}
	return installation{binary: bin, lfs: filepath.Join(layout.Root(bin), filepath.FromSlash(layout.LFS))}, nil
}

func testEnvArmed() bool {
	return configdir.EnvTruthy(os.Getenv(EnvTest))
}

// BundledBinary returns the executable in an engine resource root.
func BundledBinary(root string) string {
	layout, err := PinnedLayout()
	if err != nil {
		return ""
	}
	return bundledBinary(root, layout, hostos.Host{}.Conventions())
}

// bundledBinary finds layout's executable under root when conventions let it run.
func bundledBinary(root string, layout Layout, conventions hostos.Conventions) string {
	if root == "" {
		return ""
	}
	bin := filepath.Join(root, "gitengine", filepath.FromSlash(layout.Git))
	if isExecutable(bin, conventions) {
		return bin
	}
	return ""
}

func isExecutable(path string, conventions hostos.Conventions) bool {
	st, err := os.Stat(path) //nolint:gosec // G703 — test override or fixed bundle path
	return err == nil && !st.IsDir() && conventions.Executable(st.Mode())
}

func assertPinnedVersion(bin string) error {
	expected, err := loadPinnedReportedVersion()
	if err != nil {
		return err
	}
	found, err := versionOf(bin)
	if err != nil {
		return &UnavailableError{Reason: "missing", Expected: expected}
	}
	if found != expected {
		return &UnavailableError{
			Reason:   "version_mismatch",
			Expected: expected,
			Found:    found,
		}
	}
	return nil
}

func versionOf(bin string) (string, error) {
	ctx := context.Background()
	cmd, cleanup, err := execpkg.PrepareCommand(ctx, bin, []string{"--version"}, execpkg.ExecOpts{
		Launch: execpkg.HostLaunch("git_version_probe"),
	})
	if err != nil {
		return "", err
	}
	defer cleanup()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := execpkg.RunPrepared(ctx, cmd); err != nil {
		return "", fmt.Errorf("git --version: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return parseGitVersion(stdout.String())
}

// parseGitVersion extracts the reported version token.
func parseGitVersion(out string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(out))
	for i, f := range fields {
		if f == "version" && i+1 < len(fields) {
			tok := fields[i+1]
			if j := strings.IndexAny(tok, " \t("); j >= 0 {
				tok = tok[:j]
			}
			return tok, nil
		}
	}
	return "", fmt.Errorf("gitengine: could not parse version from %q", strings.TrimSpace(out))
}
