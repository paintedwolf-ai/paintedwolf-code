package privategit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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
	dir     string
	borrows []string
}

const checkRepoPrefix = "verify-repo-"

// openCheckRepos names the check repositories this process has open.
var openCheckRepos sync.Map

// removeAbandonedCheckRepos removes the check repositories an earlier process left in storeDir.
func removeAbandonedCheckRepos(storeDir string) error {
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		dir := filepath.Join(storeDir, entry.Name())
		if _, open := openCheckRepos.Load(dir); open || !strings.HasPrefix(entry.Name(), checkRepoPrefix) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

func newCheckRepo(objectsDir string, project ...string) (*checkRepo, error) {
	return newCheckRepoIn(filepath.Dir(objectsDir), append([]string{objectsDir}, project...)...)
}

func newStandaloneCheckRepo(storeDir string) (*checkRepo, error) {
	return newCheckRepoIn(storeDir)
}

func newCheckRepoIn(storeDir string, borrows ...string) (_ *checkRepo, err error) {
	var name [8]byte
	_, _ = rand.Read(name[:])
	dir := filepath.Join(storeDir, checkRepoPrefix+hex.EncodeToString(name[:]))
	openCheckRepos.Store(dir, struct{}{})
	defer func() {
		if err != nil {
			openCheckRepos.Delete(dir)
			err = because(CauseStoreFailed, err)
		}
	}()
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	r := &checkRepo{dir: dir, borrows: borrows}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	if err := gitrepo.CreateBorrowing(dir, borrows...); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *checkRepo) close() {
	_ = os.RemoveAll(r.dir)
	openCheckRepos.Delete(r.dir)
}

// addFile gives the check repository a copy of a file of the repository it checks.
func (r *checkRepo) addFile(name string, content []byte) error {
	return because(CauseStoreFailed, os.WriteFile(filepath.Join(r.dir, name), content, 0o600))
}

// addCopy gives the check repository a file it does not have yet.
func (r *checkRepo) addCopy(name string, content io.Reader) error {
	dst := filepath.Join(r.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return because(CauseStoreFailed, err)
	}
	file, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return because(CauseStoreFailed, err)
	}
	_, err = io.Copy(file, content)
	return because(CauseStoreFailed, errors.Join(err, file.Close()))
}

func (r *checkRepo) remove(name string) error {
	return because(CauseStoreFailed, os.Remove(filepath.Join(r.dir, filepath.FromSlash(name))))
}

// movePacks moves the packs Git wrote into the check repository to dir, each index after its pack.
func (r *checkRepo) movePacks(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	written := filepath.Join(r.dir, "objects", "pack")
	entries, err := os.ReadDir(written)
	if err != nil {
		return err
	}
	slices.SortStableFunc(entries, func(a, b os.DirEntry) int {
		index := func(e os.DirEntry) int {
			if filepath.Ext(e.Name()) == ".idx" {
				return 1
			}
			return 0
		}
		return index(a) - index(b)
	})
	for _, entry := range entries {
		if err := os.Rename(filepath.Join(written, entry.Name()), filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// run starts Git confined to the check repository, without a network. Its folder is the only one Git
// writes: a second one would be another device to Git, which renames its finished files into place.
func (r *checkRepo) run(ctx context.Context, args []string, opts gitexec.Opts, stdout io.Writer) error {
	if _, launched := gitexec.AgentLaunchFrom(ctx); launched {
		return errCheckUnderAgentLaunch
	}
	private := enginepaths.WorkerBranchesRootOf(r.dir)
	if private == "" {
		private = filepath.Dir(r.dir)
	}
	writable := []string{r.dir}
	box, applied := confine.DefaultConfinement(confine.Request{
		Roots: writable, OwnRootsOnly: true, Egress: confine.EgressDeny,
		View: confine.ViewBoundary{
			DeniedPaths: []string{private}, ReopenedPaths: writable, ReopenedReadPaths: r.borrows,
		},
	})
	if err := confine.RequireApplied(applied); err != nil {
		return because(CauseCheckNotConfined, err)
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
		err = fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
		if errors.Is(err, context.DeadlineExceeded) {
			return because(CauseCheckTimedOut, err)
		}
		return err
	}
	if code == 0 {
		return nil
	}
	err = fmt.Errorf("git %s: exit %d: %s", args[0], code, strings.TrimSpace(string(out)))
	if applied && (code == confine.HelperFailureExit || code == confine.HelperUnavailableExit) {
		return because(CauseCheckNotConfined, err)
	}
	return because(CauseCheckFailed, err)
}

// present gives those of oids that the repository can read.
func (r *checkRepo) present(ctx context.Context, oids []string) (map[string]bool, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	present := make(map[string]bool)
	sink := gitexec.NewLineWriter(func(line []byte) error {
		if fields := bytes.Fields(line); len(fields) == 1 {
			oid := string(fields[0])
			if isHexString(oid) {
				present[oid] = true
			}
		}
		return nil
	})
	input := []byte(strings.Join(oids, "\n") + "\n")
	if err := r.run(ctx, []string{"cat-file", "--batch-check=%(objectname)"}, gitexec.Opts{Input: input}, sink); err != nil {
		return nil, err
	}
	if err := sink.Flush(); err != nil {
		return nil, err
	}
	return present, nil
}
