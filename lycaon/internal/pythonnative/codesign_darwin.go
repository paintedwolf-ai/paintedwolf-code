//go:build darwin

package pythonnative

import (
	"bytes"
	"context"
	"errors"
	"time"

	execpkg "github.com/lycaon/lycaon/internal/exec"
)

const codesignTimeout = 30 * time.Second

// RunCodesign invokes Apple's /usr/bin/codesign through the typed process door
// and returns combined stdout/stderr output.
func RunCodesign(ctx context.Context, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("codesign verification requires a non-nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, codesignTimeout)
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
