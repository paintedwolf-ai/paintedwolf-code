package git

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// LargeFilesError reports Git LFS content a change needs and the remote did not
// deliver. Nothing was changed.
type LargeFilesError struct {
	Paths  []string
	Output string
}

func (e *LargeFilesError) Error() string {
	return fmt.Sprintf("fetch large files (%s): %s", strings.Join(e.Paths, ", "), e.Output)
}

// largeFiles are the Git LFS files among paths that tree holds.
type largeFiles struct {
	tree  string
	paths []string
}

// maxLargeFileFilter keeps one path filter under the platforms' limit for a
// single argument.
const maxLargeFileFilter = 64 << 10

// bringLargeFiles fetches the Git LFS content that writing paths from tree
// needs and this machine does not have. Call it before the change begins: Git
// deletes a file whose content it then cannot get, and leaves the branch where
// it was. An empty remote is the one Git would take: the current branch's own,
// else origin.
func bringLargeFiles(ctx context.Context, dir, remote, tree string, paths []string) error {
	files, err := selectLargeFiles(ctx, dir, tree, paths)
	if err != nil {
		return err
	}
	missing, err := files.missing(ctx, dir)
	if err != nil || len(missing) == 0 {
		return err
	}
	if remote == "" {
		up, err := currentUpstream(ctx, dir)
		if err != nil {
			return err
		}
		remote = cmp.Or(up.Remote, "origin")
	}
	urls, err := gitexec.ResolveRemoteURLs(ctx, dir, gitexec.RemoteIntent{Remote: remote})
	if errors.Is(err, gitexec.ErrRemoteUnresolved) {
		return &LargeFilesError{Paths: missing, Output: "no remote to fetch them from"}
	}
	if err != nil {
		return err
	}
	return eachLargeFileFilter(missing, func(filter string) error {
		out, code, err := gitexec.RunLFS(ctx, dir, []string{"fetch", "--include=" + filter, remote, tree}, networkOpts(urls[0], NetworkCommandTimeout))
		if err == nil && code != 0 {
			err = &LargeFilesError{Paths: missing, Output: strings.TrimSpace(string(out))}
		}
		return err
	})
}

// missing asks git-lfs, which knows where the repository keeps its content.
func (f largeFiles) missing(ctx context.Context, dir string) ([]string, error) {
	var missing []string
	err := eachLargeFileFilter(f.paths, func(filter string) error {
		var out bytes.Buffer
		diagnostics, code, err := gitexec.RunLFSTo(ctx, dir, []string{"ls-files", "--json", "--include=" + filter, f.tree}, hermeticOpts(0), &out)
		if errors.Is(err, os.ErrNotExist) {
			// Without the helper Git writes pointers and contacts nothing.
			return nil
		}
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("list large files: %s", bytes.TrimSpace(diagnostics))
		}
		var listed struct {
			Files []struct {
				Name       string `json:"name"`
				Downloaded bool   `json:"downloaded"`
			} `json:"files"`
		}
		if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
			return fmt.Errorf("list large files: %w", err)
		}
		for _, file := range listed.Files {
			if !file.Downloaded {
				missing = append(missing, file.Name)
			}
		}
		return nil
	})
	return missing, err
}

func eachLargeFileFilter(paths []string, run func(filter string) error) error {
	for len(paths) > 0 {
		filter := lfsLiteral(paths[0])
		paths = paths[1:]
		for len(paths) > 0 && len(filter)+len(paths[0]) < maxLargeFileFilter {
			filter += "," + lfsLiteral(paths[0])
			paths = paths[1:]
		}
		if err := run(filter); err != nil {
			return err
		}
	}
	return nil
}

// lfsLiteral makes a path a filter for itself; a comma separates filters and
// has no escape, so it matches as any one character.
func lfsLiteral(path string) string {
	return "/" + strings.NewReplacer(",", "?", "*", "?", "[", "?", "]", "?", "\\", "?").Replace(path)
}

func selectLargeFiles(ctx context.Context, dir, tree string, paths []string) (largeFiles, error) {
	files := largeFiles{tree: tree}
	if len(paths) == 0 {
		return files, nil
	}
	opts := hermeticOpts(0)
	opts.Input = []byte(strings.Join(paths, "\x00") + "\x00")
	var record []string
	err := gitexec.RunRecords(ctx, dir, []string{"check-attr", "--source=" + tree, "--stdin", "-z", "filter"}, opts, func(raw []byte) error {
		// Records come in threes: path, attribute, value.
		if record = append(record, string(raw)); len(record) == 3 {
			if record[2] == "lfs" {
				files.paths = append(files.paths, record[0])
			}
			record = record[:0]
		}
		return nil
	})
	return files, err
}

// bringLargeFilesFor fetches what moving the checkout to commit will write.
func bringLargeFilesFor(ctx context.Context, dir, remote, commit string) error {
	paths, err := switchedPaths(ctx, dir, commit)
	if err != nil {
		return err
	}
	return bringLargeFiles(ctx, dir, remote, commit, paths)
}

// bringCommittedLargeFiles fetches what putting changed files back to head will
// write. A repository without a commit has no head.
func bringCommittedLargeFiles(ctx context.Context, dir, head string) error {
	if head == "" {
		return nil
	}
	changed, err := gitPaths(ctx, dir, "diff", "--name-only", "--no-renames", "--diff-filter=a", "-z", head, "--")
	if err != nil {
		return err
	}
	return bringLargeFiles(ctx, dir, "", head, changed)
}

// bringMergeLargeFiles fetches what merging source writes, and what taking the
// merge back would write.
func bringMergeLargeFiles(ctx context.Context, dir, source string) error {
	if err := bringLargeFilesFor(ctx, dir, "", source); err != nil {
		return err
	}
	head, err := ReadHeadSHA(dir)
	if err != nil {
		return err
	}
	replaced, err := gitPaths(ctx, dir, "diff-tree", "-r", "--name-only", "--no-renames", "--diff-filter=d", "-z", source, head, "--")
	if err != nil {
		return err
	}
	return bringLargeFiles(ctx, dir, "", head, replaced)
}

// bringAllLargeFiles fetches what a new checkout of commit will write.
func bringAllLargeFiles(ctx context.Context, dir, commit string) error {
	paths, err := gitPaths(ctx, dir, "ls-tree", "-r", "--name-only", "-z", commit)
	if err != nil {
		return err
	}
	return bringLargeFiles(ctx, dir, "", commit, paths)
}

// bringLargeFilesForBranch covers a branch that exists only on a single remote,
// which Git DWIM-creates on checkout. Ambiguous multi-remote matches fail in
// Git itself without changing files, so only a unique match pre-fetches from
// its owning remote.
func bringLargeFilesForBranch(ctx context.Context, dir, branch string) error {
	commit, err := ResolveOptionalObject(ctx, dir, branch+"^{commit}")
	if err != nil {
		return err
	}
	if commit != "" {
		return bringLargeFilesFor(ctx, dir, "", commit)
	}
	out, err := restoreGit(ctx, dir, hermeticOpts(0), "for-each-ref", "--format=%(refname) %(objectname)", "refs/remotes/*/"+branch)
	if err != nil {
		return err
	}
	var matchRemote, matchCommit string
	matches := 0
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		rest, ok := strings.CutPrefix(fields[0], "refs/remotes/")
		if !ok {
			continue
		}
		remote, _, ok := strings.Cut(rest, "/")
		if !ok || remote == "" {
			continue
		}
		matches++
		matchRemote, matchCommit = remote, fields[1]
	}
	if matches != 1 {
		return nil
	}
	return bringLargeFilesFor(ctx, dir, matchRemote, matchCommit)
}
