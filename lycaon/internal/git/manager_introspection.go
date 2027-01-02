package git

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/repochange"
)

// Show returns commit patch or file content at ref.
func (m *gitDiffStatusManager) Show(ctx context.Context, projectDir string, opts GitShowOpts) (*GitShowResult, error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(opts.Ref)
	if ref == "" {
		ref = "HEAD"
	}
	if err := validateGitRef(ref, "ref"); err != nil {
		return nil, err
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultGitShowMaxBytes
	}
	path := opts.Path

	var args []string
	kind := "commit"
	if path != "" {
		kind = "blob"
		if opts.Stat {
			args = []string{"show", "--no-color", "--stat", gitargv.EndOfOptions, ref, "--", filepath.ToSlash(path)}
		} else {
			args = []string{"show", "--no-color", gitargv.EndOfOptions, ref + ":" + filepath.ToSlash(path)}
		}
	} else {
		if opts.Stat {
			args = []string{"show", "--no-color", "--stat", gitargv.EndOfOptions, ref}
		} else {
			args = []string{"show", "--no-color", "--format=fuller", gitargv.EndOfOptions, ref}
		}
	}
	out, code, err := gitexec.Run(ctx, dir, args, hermeticOpts(0))
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("git show failed: %s", strings.TrimSpace(string(out)))
	}
	content, truncated := truncateUTF8(out, maxBytes)
	return &GitShowResult{
		Ref:       ref,
		Path:      filepath.ToSlash(path),
		Kind:      kind,
		Content:   content,
		Truncated: truncated,
		Stat:      opts.Stat,
	}, nil
}

// Blame returns per-line attribution for a path.
func (m *gitDiffStatusManager) Blame(ctx context.Context, projectDir string, opts GitBlameOpts) ([]GitBlameLine, error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return nil, err
	}
	path := opts.Path
	if path == "" {
		return nil, fmt.Errorf("path is required")
	}
	if binary, binErr := isBinaryWorktreeFile(dir, path); binErr == nil && binary {
		return nil, fmt.Errorf("binary file blame not supported")
	}
	maxLines := opts.MaxLines
	if maxLines <= 0 {
		maxLines = DefaultGitBlameMaxLines
	}
	start := opts.StartLine
	end := opts.EndLine
	if start <= 0 {
		start = 1
	}
	if end <= 0 || end < start {
		end = start + maxLines - 1
	}
	if end-start+1 > maxLines {
		end = start + maxLines - 1
	}
	args := []string{"blame", "--line-porcelain",
		"-L", fmt.Sprintf("%d,%d", start, end),
		"--", path,
	}
	out, code, err := gitexec.Run(ctx, dir, args, hermeticOpts(0))
	if err != nil {
		return nil, err
	}
	if code != 0 {
		msg := strings.TrimSpace(string(out))
		return nil, fmt.Errorf("git blame failed: %s", msg)
	}
	return parseBlamePorcelain(out)
}

// Restore applies Git's native restore modes to explicit paths. Beside an error
// the result says whether Git had started, and which files it may have filled.
func (m *gitDiffStatusManager) Restore(ctx context.Context, projectDir string, opts GitRestoreOpts) (OperationResult, error) {
	var result OperationResult
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return result, err
	}
	if len(opts.Paths) == 0 {
		return result, fmt.Errorf("paths are required")
	}
	source := strings.TrimSpace(opts.Source)
	staged, worktree := opts.Staged, opts.Worktree
	if !staged && !worktree {
		worktree = true
	}
	if source == "" && staged {
		source = "HEAD"
	}
	if source != "" {
		if err := validateGitRef(source, "restore source"); err != nil {
			return result, err
		}
	}
	var prepared *restoreReview
	refuseIgnored := func() error {
		if !worktree {
			return nil
		}
		writes, err := overwrites(ctx, dir, source, opts.Paths...)
		if err != nil {
			return err
		}
		if opts.Review != nil {
			writes.shows = writes.names
			if prepared != nil {
				writes.shows = prepared.shows
			}
		}
		return refuseReplacingIgnored(ctx, dir, writes)
	}
	if err := refuseIgnored(); err != nil {
		return result, err
	}
	mode := restoreMode{staged: staged, worktree: worktree, fromIndex: source == "", checkout: opts.Checkout}
	prepared, err = prepareRestoreReview(ctx, dir, source, mode, opts.Paths)
	if err != nil {
		return result, err
	}
	defer func() {
		if prepared != nil {
			prepared.close()
		}
	}()
	if len(prepared.named) == 0 && (opts.Review == nil || opts.BeforeWorktree == nil) {
		return result, nil
	}
	changing := ctx
	if opts.Review != nil {
		if err := opts.Review(ctx, prepared.files); err != nil {
			return result, err
		}
		if opts.BeforeWorktree != nil {
			if err := prepared.validate(ctx, dir); err != nil {
				return result, err
			}
			if err := opts.BeforeWorktree(ctx); err != nil {
				return result, err
			}
			source = prepared.source
			prepared.close()
			if prepared, err = prepareRestoreReview(ctx, dir, source, mode, opts.Paths); err != nil {
				return result, err
			}
			if opts.ReviewSaved != nil {
				if err := opts.ReviewSaved(ctx, prepared.files); err != nil {
					return result, err
				}
			}
		}
		if len(prepared.named) == 0 {
			return result, nil
		}
		if changing, err = openReviewed(ctx, opts.Approved, dir, prepared.files, false); err != nil {
			return result, err
		}
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return result, err
	}
	defer release()
	if err := prepared.validate(ctx, dir); err != nil {
		return result, err
	}
	source = prepared.source
	if err := refuseIgnored(); err != nil {
		return result, err
	}
	effect, finish, err := gitstate.BeginMutation(changing, dir, gitstate.MutationPaths{Exact: prepared.worktreePaths()})
	if err != nil {
		return result, err
	}
	defer finish()
	args := []string{"--literal-pathspecs", "restore", "--source=" + source, "--pathspec-from-file=-", "--pathspec-file-nul"}
	if staged {
		args = append(args, "--staged")
	}
	if worktree {
		args = append(args, "--worktree")
	}
	// Git gets the compared files, not the folders: it cannot reach a file the
	// review did not show.
	run := hermeticOpts(0)
	run.Input = []byte(strings.Join(prepared.named, "\x00"))
	result.Attempted, result.Paths = true, prepared.changed
	out, code, err := gitexec.Change(effect, dir, args, run)
	notifyRepoChange(effect, dir, repochange.WorktreeChanged)
	result.Changed, _ = observeFiles(dir, prepared.files) // A file without the reviewed content says so itself.
	if err != nil {
		return result, err
	}
	if code != 0 {
		return result, fmt.Errorf("git restore failed: %s", strings.TrimSpace(string(out)))
	}
	return result, nil
}

// RevParse resolves refs to SHAs (peeled for annotated tags).
func (m *gitBranchManager) RevParse(ctx context.Context, projectDir string, refs []string) ([]GitRefEntry, error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("refs are required")
	}
	out := make([]GitRefEntry, 0, len(refs))
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if err := validateGitRef(ref, "ref"); err != nil {
			return nil, err
		}
		shaOut, code, runErr := gitexec.Run(ctx, dir, []string{"rev-parse", "--verify", gitargv.EndOfOptions, ref}, hermeticOpts(0))
		if runErr != nil {
			return nil, runErr
		}
		if code != 0 {
			return nil, fmt.Errorf("git rev-parse %q failed: %s", ref, strings.TrimSpace(string(shaOut)))
		}
		entry := GitRefEntry{
			Ref: ref,
			SHA: strings.TrimSpace(string(shaOut)),
		}
		peeledOut, peelCode, peelErr := gitexec.Run(ctx, dir, []string{"rev-parse", "--verify", gitargv.EndOfOptions, ref + "^{}"}, hermeticOpts(0))
		if peelErr == nil && peelCode == 0 {
			peeled := strings.TrimSpace(string(peeledOut))
			if peeled != "" && peeled != entry.SHA {
				entry.Peeled = peeled
			}
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("refs are required")
	}
	return out, nil
}

// Branches lists local branches and marks the current branch.
func (m *gitBranchManager) Branches(ctx context.Context, projectDir string, maxBranches int) ([]GitBranchEntry, error) {
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return nil, err
	}
	if maxBranches <= 0 {
		maxBranches = DefaultGitBranchesMax
	}
	current, curErr := m.Branch(ctx, projectDir)
	if curErr != nil {
		current = ""
	}
	var branches []GitBranchEntry
	diag, code, err := gitexec.RunLines(ctx, dir, []string{"for-each-ref",
		"--format=%(refname:short)",
		"refs/heads/",
	}, hermeticOpts(0), func(line []byte) error {
		if len(branches) >= maxBranches {
			return nil
		}
		name := string(line)
		if name == "" {
			return nil
		}
		branches = append(branches, GitBranchEntry{
			Name:    name,
			Current: name == current,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("git for-each-ref failed: %s", strings.TrimSpace(string(diag)))
	}
	return branches, nil
}

func parseBlamePorcelain(raw []byte) ([]GitBlameLine, error) {
	lines := strings.Split(string(raw), "\n")
	var out []GitBlameLine
	var cur *GitBlameLine
	for _, line := range lines {
		if strings.HasPrefix(line, "\t") {
			if cur == nil {
				continue
			}
			cur.Content = strings.TrimPrefix(line, "\t")
			out = append(out, *cur)
			cur = nil
			continue
		}
		if line == "" {
			continue
		}
		if cur == nil {
			fields := strings.Fields(line)
			if len(fields) == 3 || len(fields) == 4 {
				oid := strings.TrimPrefix(fields[0], "^")
				origLine, err1 := strconv.Atoi(fields[1])
				finalLine, err2 := strconv.Atoi(fields[2])
				groupValid := true
				if len(fields) == 4 {
					groupLines, err3 := strconv.Atoi(fields[3])
					groupValid = err3 == nil && groupLines > 0
				}
				if isObjectName(oid) && err1 == nil && origLine > 0 && err2 == nil && finalLine > 0 && groupValid {
					cur = &GitBlameLine{
						Line:   finalLine,
						Commit: oid,
					}
				}
			}
			continue
		}
		if strings.HasPrefix(line, "author ") {
			cur.Author = strings.TrimPrefix(line, "author ")
		} else if strings.HasPrefix(line, "author-time ") {
			sec, parseErr := strconv.ParseInt(strings.TrimPrefix(line, "author-time "), 10, 64)
			if parseErr == nil {
				cur.Date = time.Unix(sec, 0).UTC()
			}
		}
	}
	return out, nil
}

func truncateUTF8(b []byte, max int) (string, bool) {
	if len(b) <= max {
		return string(b), false
	}
	return string(b[:max]), true
}

func isBinaryWorktreeFile(projectDir, relPath string) (bool, error) {
	full := filepath.Join(projectDir, filepath.FromSlash(relPath))
	file, err := gitrepo.File(full).Open()
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	reader := bufio.NewReader(file)
	for {
		_, err := reader.ReadSlice(0)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, io.EOF):
			return false, nil
		case !errors.Is(err, bufio.ErrBufferFull):
			return false, err
		}
	}
}
