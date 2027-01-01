package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

const gitlinkMode = "160000"

// MissingCommit is a commit that landed history names in an inner repository which does not have it.
type MissingCommit struct {
	Repository layeredfs.QualifiedPath `json:"repository"`
	Commit     string                  `json:"commit"`
}

// missingInnerCommits lists what the worker's own commits name in inner repositories and the project
// lacks after the landing. Git permits that: someone may still fetch such a commit.
func (txn *Transaction) missingInnerCommits(ctx context.Context, m Manifest, roots map[string]string, primary string) ([]MissingCommit, error) {
	targets, err := m.PrivateGit.refTargets(ctx, roots, primary)
	if err != nil {
		return nil, err
	}
	var missing []MissingCommit
	for _, target := range targets {
		_, common, err := txn.verifyRecordedRootGitDirs(target)
		if err != nil {
			return nil, err
		}
		named, err := namedInnerCommits(ctx, target, common, m.WorkerID, m.CheckpointID)
		if err != nil {
			return nil, err
		}
		rootID, _, _ := strings.Cut(target.targetKey, "/")
		for _, link := range named {
			rel := path.Join(target.rootPath, link.path)
			held, err := txn.holdsCommit(ctx, target.rootDir, rootID, rel, link.oid)
			if err != nil {
				return nil, err
			}
			if !held {
				missing = append(missing, MissingCommit{Repository: layeredfs.QualifiedPath{RootID: rootID, Rel: rel}, Commit: link.oid})
			}
		}
	}
	return missing, nil
}

type innerCommit struct{ path, oid string }

// namedInnerCommits reads which inner commits the worker's commits add to the repository's history.
func namedInnerCommits(ctx context.Context, target gitRefTarget, common, workerID, checkpointID string) ([]innerCommit, error) {
	args := []string{"--git-dir=" + common, "log", "--ignore-missing", "--raw", "-m", "-z", "--no-abbrev", "--no-renames", "--format="}
	for _, oid := range target.refs {
		args = append(args, oid)
	}
	args = append(args, "--not", "--exclude=refs/lycaon/workers/"+workerID+"/*", "--exclude=refs/lycaon/checkpoints/"+checkpointID+"/*", "--all", "--")
	out, code, err := gitexec.Run(ctx, target.repoRoot, args, gitexec.Opts{Profile: gitexec.ProfileHermetic})
	if err != nil || code != 0 {
		return nil, errors.Join(err, fmt.Errorf("checkpoint: read the landed commits of %q (exit %d): %s", target.targetKey, code, strings.TrimSpace(string(out))))
	}
	var named []innerCommit
	seen := map[innerCommit]bool{}
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(fields); i++ {
		change, raw := strings.CutPrefix(strings.TrimSpace(fields[i]), ":")
		if !raw {
			continue
		}
		i++
		part := strings.Fields(change)
		if len(part) != 5 || part[1] != gitlinkMode {
			continue
		}
		if link := (innerCommit{path: fields[i], oid: part[3]}); !seen[link] {
			seen[link] = true
			named = append(named, link)
		}
	}
	return named, nil
}

// holdsCommit reports whether the project's repository at rel has the commit.
func (txn *Transaction) holdsCommit(ctx context.Context, rootDir, rootID, rel, oid string) (bool, error) {
	dir, found, err := repositoryFolder(rootDir, rel)
	if err != nil || !found {
		return false, err
	}
	_, common, err := txn.resolveRootGitDirs(gitRefTarget{repoRoot: dir, rootDir: rootDir, rootPath: rel, targetKey: RepositoryKey(rootID, rel)})
	if err != nil {
		// A repository outside the granted folders is not read, so nothing proves that it has the commit.
		return false, ctx.Err()
	}
	present, err := presentObjects(ctx, dir, common, []string{oid})
	return len(present) != 0, err
}
