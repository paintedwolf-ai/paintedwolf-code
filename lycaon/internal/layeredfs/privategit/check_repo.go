package privategit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// errCheckUnderAgentLaunch refuses a check whose context carries a command's launch: the store it
// reads lies outside what that command may reach.
var errCheckUnderAgentLaunch = errors.New("privategit: repository checks need the context from before the command's launch")

// checkRepo is a bare repository of our own that borrows the retained objects. Git reads copied
// indexes and retained objects through it and never opens a repository a worker can write, so
// nothing in such a repository decides what Git does.
type checkRepo struct {
	dir        string
	objectsDir string
	outputs    []string
}

// newCheckRepo makes a check repository whose Git may also write below outputs.
func newCheckRepo(objectsDir string, outputs ...string) (_ *checkRepo, err error) {
	dir, err := os.MkdirTemp(filepath.Dir(objectsDir), "verify-repo-*")
	if err != nil {
		return nil, err
	}
	r := &checkRepo{dir: dir, objectsDir: objectsDir, outputs: outputs}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	for _, sub := range gitrepo.BorrowingMetadataDirs() {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	for name, content := range map[string]string{
		"HEAD":                    "ref: refs/heads/main\n",
		"config":                  "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n",
		"objects/info/alternates": objectsDir + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(content), 0o600); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *checkRepo) close() { _ = os.RemoveAll(r.dir) }

// run starts Git confined to the check repository, its outputs and the retained objects, without a network.
func (r *checkRepo) run(ctx context.Context, args []string, opts gitexec.Opts, stdout io.Writer) error {
	if _, launched := gitexec.AgentLaunchFrom(ctx); launched {
		return errCheckUnderAgentLaunch
	}
	private := enginepaths.WorkerBranchesRootOf(r.dir)
	if private == "" {
		private = filepath.Dir(r.objectsDir)
	}
	writable := append([]string{r.dir}, r.outputs...)
	box, applied := confine.DefaultConfinement(confine.Request{
		Roots: writable, Egress: confine.EgressDeny,
		View: confine.ViewBoundary{
			DeniedPaths: []string{private}, ReopenedPaths: writable, ReopenedReadPaths: []string{r.objectsDir},
		},
	})
	if err := confine.RequireApplied(applied); err != nil {
		return err
	}
	if applied {
		plan := exec.AgentLaunch(exec.LaunchAgentCommand, "git", box).WithPathAuthority(confine.NativeLaunchPaths(r.dir))
		ctx = gitexec.WithAgentLaunch(ctx, gitexec.AgentLaunch{Plan: plan})
	} else {
		ctx = gitexec.WithHostPurpose(ctx, "private_repository_check")
	}
	opts.Profile = gitexec.ProfileHermetic
	out, code, err := gitexec.RunTo(ctx, r.dir, args, opts, stdout)
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	if code != 0 {
		return fmt.Errorf("git %s: exit %d: %s", args[0], code, strings.TrimSpace(string(out)))
	}
	return nil
}
