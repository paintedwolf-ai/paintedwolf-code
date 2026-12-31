package git

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/repochange"
)

// networkCommands are the remote subcommands NetworkCommand runs.
var networkCommands = map[string]bool{"fetch": true, "push": true, "ls-remote": true}

// NetworkCommandTimeout bounds one network command.
const NetworkCommandTimeout = 10 * time.Minute

// NetworkCommand runs fetch, push or ls-remote with the host's credential
// helper and proxy policy, streaming Git's stdout. fetch and push hold the
// repository lease; none of them touch the work tree or index.
func (m *Manager) NetworkCommand(ctx context.Context, dir string, args []string, stdout io.Writer) ([]byte, int, error) {
	if len(args) == 0 || !networkCommands[args[0]] {
		return nil, -1, fmt.Errorf("git: %q is not a network command", firstArg(args))
	}
	if args[0] != "ls-remote" {
		release, err := gitlease.Repository(ctx, dir)
		if err != nil {
			return nil, -1, err
		}
		defer release()
	}
	return runNetworkCommand(ctx, dir, args, stdout)
}

func runNetworkCommand(ctx context.Context, dir string, args []string, stdout io.Writer) ([]byte, int, error) {
	opts := networkOpts("", NetworkCommandTimeout)
	opts.ExtraConfig = []string{"color.ui=false", "fetch.recurseSubmodules=false", "submodule.recurse=false"}
	diagnostics, code, err := gitexec.RunTo(ctx, dir, args, opts, stdout)
	if err == nil && args[0] != "ls-remote" {
		notifyRepoChange(ctx, dir, repochange.RefsChanged)
	}
	return diagnostics, code, err
}

// CloneCommand clones url into destDir with admitted clone flags, holding the
// source and destination leases and claiming an exclusive destination directory.
func CloneCommand(ctx context.Context, url, destDir string, flags []string, stdout io.Writer) ([]byte, int, error) {
	if err := gitargv.ValidateCloneURL(url); err != nil {
		return nil, -1, err
	}
	parent, err := absProjectDir(filepath.Dir(destDir))
	if err != nil {
		return nil, -1, err
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, -1, fmt.Errorf("resolve clone parent: %w", err)
	}
	destDir = filepath.Join(parent, filepath.Base(destDir))
	resolvedURL, releaseSource, err := gitlease.CloneSource(ctx, parent, url)
	if err != nil {
		return nil, -1, err
	}
	defer releaseSource()
	release, err := gitlease.Path(ctx, destDir)
	if err != nil {
		return nil, -1, err
	}
	defer release()
	owned, err := claimCloneDestination(destDir)
	if err != nil {
		return nil, -1, err
	}
	args := append(append([]string{"clone"}, flags...), "--", resolvedURL, destDir)
	opts := networkOpts(resolvedURL, NetworkCommandTimeout)
	opts.ExtraConfig = []string{"color.ui=false", "fetch.recurseSubmodules=false", "submodule.recurse=false"}
	diagnostics, code, err := gitexec.RunTo(ctx, parent, args, opts, stdout)
	if err != nil {
		return diagnostics, code, owned.failed(err)
	}
	if code != 0 {
		_ = owned.failed(fmt.Errorf("git clone failed"))
		return diagnostics, code, nil
	}
	return diagnostics, 0, nil
}
