//go:build darwin

package pythonnative

import (
	"bytes"
	"context"
	"time"

	execpkg "github.com/lycaon/lycaon/internal/exec"
)

const codesignTimeout = 30 * time.Second

// RunCodesign invokes Apple's /usr/bin/codesign through the typed process door
// and returns combined stdout/stderr output.
func RunCodesign(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), codesignTimeout)
	defer cancel()
	cmd, cleanup, err := execpkg.PrepareCommand(ctx, "/usr/bin/codesign", args, execpkg.ExecOpts{
		Launch: execpkg.HostLaunch("bundle_verification"),
	})
	if err != nil {
		return nil, err
	}
	defer cleanup()
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	err = execpkg.RunPrepared(ctx, cmd)
	return combined.Bytes(), err
}
