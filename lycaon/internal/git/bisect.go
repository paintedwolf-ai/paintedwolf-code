package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
)

// BisectState is a bisect session as Git records it: BISECT_* files in the
// worktree's Git directory and refs under refs/bisect, so the host and a
// user's own git bisect read and continue the same session.
type BisectState struct {
	Active bool
	// Start is the branch name or commit the session returns to.
	Start string
	// New and Old are the terms for the bad and good states.
	New, Old string
	// Names is the quoted pathspec record, including its leading "--".
	Names string
	Log   string
	Bad   string
	Good  []string
	Skip  []string
}

// BisectStep is the next action of a session.
type BisectStep struct {
	// Waiting names the missing verdicts before a search can begin.
	Waiting string
	// First is the first new commit once it is determined.
	First string
	// Candidates are the possible first new commits when only skipped
	// commits remain.
	Candidates []string
	// Next is the commit to test, with Git's remaining count and steps.
	Next             string
	Remaining, Steps int
}

var bisectFiles = []string{"BISECT_START", "BISECT_TERMS", "BISECT_NAMES", "BISECT_LOG", "BISECT_EXPECTED_REV", "BISECT_ANCESTORS_OK", "BISECT_RUN", "BISECT_FIRST_PARENT", "BISECT_HEAD"}

func bisectPath(_ context.Context, dir, name string) (string, error) {
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(repo.GitDir, name), nil
}

func readBisectFile(ctx context.Context, dir, name string) (string, bool, error) {
	path, err := bisectPath(ctx, dir, name)
	if err != nil {
		return "", false, err
	}
	data, err := gitrepo.File(path).Read(gitrepo.MaxConfigBytes)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	return string(data), err == nil, err
}

// ReadBisect reads the session state; Active is false outside a session.
func ReadBisect(ctx context.Context, dir string) (BisectState, error) {
	state := BisectState{New: "bad", Old: "good"}
	start, ok, err := readBisectFile(ctx, dir, "BISECT_START")
	if err != nil || !ok {
		return state, err
	}
	state.Active, state.Start = true, trimGitSpace([]byte(start))
	if terms, ok, err := readBisectFile(ctx, dir, "BISECT_TERMS"); err != nil {
		return state, err
	} else if ok {
		if lines := strings.Split(strings.TrimSpace(terms), "\n"); len(lines) == 2 {
			state.New, state.Old = lines[0], lines[1]
		}
	}
	if state.Names, _, err = readBisectFile(ctx, dir, "BISECT_NAMES"); err != nil {
		return state, err
	}
	state.Names = strings.TrimSuffix(state.Names, "\n")
	if state.Log, _, err = readBisectFile(ctx, dir, "BISECT_LOG"); err != nil {
		return state, err
	}
	if done, err := readBisectRefsFast(dir, &state); done || err != nil {
		return state, err
	}
	marks, err := BisectMarks(ctx, dir)
	for _, mark := range marks {
		switch {
		case mark.Ref == "refs/bisect/"+state.New:
			state.Bad = mark.Object
		case strings.HasPrefix(mark.Ref, "refs/bisect/"+state.Old+"-"):
			state.Good = append(state.Good, mark.Object)
		case strings.HasPrefix(mark.Ref, "refs/bisect/skip-"):
			state.Skip = append(state.Skip, mark.Object)
		}
	}
	return state, err
}

// readBisectRefsFast reports false when Git has to answer. A ref that is no
// ordinary file is an error, as Git would wait for a pipe there.
func readBisectRefsFast(dir string, state *BisectState) (bool, error) {
	repo, _ := gitrepo.Discover(dir)
	if repo.GitDir == "" || repo.CommonDir == "" {
		return false, nil
	}
	if hasBisect, err := packedRefsHave(repo.CommonDir, "refs/bisect/"); err != nil || hasBisect {
		return false, nil //nolint:nilerr // Fall back to Git when packed-refs cannot be read directly.
	}
	refsDir := filepath.Join(repo.WorktreeStorageDir(), "refs", "bisect")
	entries, err := os.ReadDir(refsDir)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, nil //nolint:nilerr // Fall back to Git when refs/bisect cannot be read directly.
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return false, nil
		}
		raw, err := gitrepo.File(filepath.Join(refsDir, entry.Name())).Read(gitrepo.MaxRefBytes)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		oid := strings.TrimSpace(string(raw))
		if !validObjectID(oid) {
			return false, nil
		}
		name := "refs/bisect/" + entry.Name()
		switch {
		case name == "refs/bisect/"+state.New:
			state.Bad = oid
		case strings.HasPrefix(name, "refs/bisect/"+state.Old+"-"):
			state.Good = append(state.Good, oid)
		case strings.HasPrefix(name, "refs/bisect/skip-"):
			state.Skip = append(state.Skip, oid)
		}
	}
	return true, nil
}

// BisectMark is one reference below refs/bisect.
type BisectMark struct{ Ref, Object string }

// BisectMarks lists the marks in this checkout, whoever made them.
func BisectMarks(ctx context.Context, dir string) ([]BisectMark, error) {
	var marks []BisectMark
	err := bisectLines(ctx, dir, []string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/bisect/"}, func(line string) error {
		ref, object, _ := strings.Cut(line, " ")
		marks = append(marks, BisectMark{Ref: ref, Object: object})
		return nil
	})
	return marks, err
}

// WriteBisect records the session files and refs under the repository lease.
// Log text is appended; an empty Start keeps the existing file.
func WriteBisect(ctx context.Context, dir string, files map[string]string, appendLog string, refs map[string]string) error {
	return changeBisect(ctx, dir, func(effect gitstate.Effect) error {
		return writeBisect(effect, dir, files, appendLog, refs)
	})
}

// StartBisect replaces any earlier session, so a repository is never left
// between the two.
func StartBisect(ctx context.Context, dir string, files map[string]string, log string, refs map[string]string) error {
	return changeBisect(ctx, dir, func(effect gitstate.Effect) error {
		if _, err := clearBisect(effect, dir); err != nil {
			return err
		}
		return writeBisect(effect, dir, files, log, refs)
	})
}

func changeBisect(ctx context.Context, dir string, change func(gitstate.Effect) error) error {
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return err
	}
	defer release()
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
	if err != nil {
		return err
	}
	defer finish()
	return change(effect)
}

func writeBisect(effect gitstate.Effect, dir string, files map[string]string, appendLog string, refs map[string]string) error {
	for name, content := range files {
		path, err := bisectPath(effect, dir, name)
		if err != nil {
			return err
		}
		if _, err := fseffect.Replace(fseffect.ReplaceRequest{Location: fseffect.Location{Root: filepath.Dir(path), Rel: filepath.Base(path)}, Source: strings.NewReader(content), Mode: 0o644, PreserveMode: true}); err != nil {
			return err
		}
	}
	if appendLog != "" {
		path, err := bisectPath(effect, dir, "BISECT_LOG")
		if err != nil {
			return err
		}
		f, err := fseffect.OpenWrite(fseffect.Location{Root: filepath.Dir(path), Rel: filepath.Base(path)}, true, 0o644)
		if err != nil {
			return err
		}
		_, err = f.WriteString(appendLog)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	repo, repoErr := gitrepo.Discover(dir)
	for ref, oid := range refs {
		if repoErr == nil && repo.CommonDir != "" && strings.HasPrefix(ref, "refs/bisect/") && !strings.Contains(ref, "..") && validObjectID(oid) {
			if _, err := fseffect.Replace(fseffect.ReplaceRequest{Location: fseffect.Location{Root: repo.WorktreeStorageDir(), Rel: filepath.FromSlash(ref)}, Source: strings.NewReader(oid + "\n"), Mode: 0o644, DirMode: 0o755, PreserveMode: true}); err == nil {
				continue
			}
		}
		if _, err := changeGit(effect, dir, hermeticOpts(0), "update-ref", "--no-deref", ref, oid); err != nil {
			return err
		}
	}
	return nil
}

// ClearBisect removes every session file and ref. It returns the marks it deleted,
// also with an error.
func ClearBisect(ctx context.Context, dir string) ([]BisectMark, error) {
	var deleted []BisectMark
	err := changeBisect(ctx, dir, func(effect gitstate.Effect) error {
		var clearErr error
		deleted, clearErr = clearBisect(effect, dir)
		return clearErr
	})
	return deleted, err
}

// clearBisect removes every session file and ref under an active mutation effect.
func clearBisect(effect gitstate.Effect, dir string) ([]BisectMark, error) {
	deleted, cleared := clearBisectRefsFast(dir)
	if !cleared {
		marks, err := BisectMarks(effect, dir)
		if err != nil {
			return deleted, err
		}
		for _, mark := range marks {
			if _, err := changeGit(effect, dir, hermeticOpts(0), "update-ref", "--no-deref", "-d", mark.Ref); err != nil {
				return deleted, err
			}
			deleted = append(deleted, mark)
		}
	}
	for _, name := range bisectFiles {
		path, err := bisectPath(effect, dir, name)
		if err != nil {
			return deleted, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return deleted, err
		}
	}
	return deleted, nil
}

// clearBisectRefsAfterReadDir is an optional test hook invoked between
// enumerating refs/bisect and removing its entries.
var clearBisectRefsAfterReadDir func()

// clearBisectRefsFast deletes loose marks without Git. cleared is false if Git has to
// delete what is left.
func clearBisectRefsFast(dir string) (deleted []BisectMark, cleared bool) {
	repo, err := gitrepo.Discover(dir)
	if err != nil || repo.GitDir == "" || repo.CommonDir == "" {
		return nil, false
	}
	if hasBisect, err := packedRefsHave(repo.CommonDir, "refs/bisect/"); err != nil || hasBisect {
		return nil, false
	}
	storage, err := os.OpenRoot(repo.WorktreeStorageDir())
	if err != nil {
		return nil, false
	}
	defer func() { _ = storage.Close() }()
	refsInfo, err := storage.Lstat("refs")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true
	}
	if err != nil || !refsInfo.IsDir() {
		return nil, false
	}
	bisectRel := filepath.Join("refs", "bisect")
	bisectInfo, err := storage.Lstat(bisectRel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true
	}
	if err != nil || !bisectInfo.IsDir() {
		return nil, false
	}
	bisectRoot, err := storage.OpenRoot(bisectRel)
	if err != nil {
		return nil, false
	}
	defer func() { _ = bisectRoot.Close() }()
	bisectDir, err := bisectRoot.Open(".")
	if err != nil {
		return nil, false
	}
	defer func() { _ = bisectDir.Close() }()
	openedInfo, err := bisectDir.Stat()
	if err != nil || !openedInfo.IsDir() || !os.SameFile(bisectInfo, openedInfo) {
		return nil, false
	}
	entries, err := bisectDir.ReadDir(-1)
	if err != nil {
		return nil, false
	}
	if clearBisectRefsAfterReadDir != nil {
		clearBisectRefsAfterReadDir()
	}
	for _, entry := range entries {
		// Git refuses to delete a mark that another command has locked.
		if !entry.Type().IsRegular() || strings.HasSuffix(entry.Name(), ".lock") {
			return nil, false
		}
	}
	for _, entry := range entries {
		object, err := gitrepo.ReadFileIn(bisectRoot, entry.Name(), gitrepo.MaxRefBytes)
		if err == nil {
			err = bisectRoot.Remove(entry.Name())
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return deleted, false
		}
		deleted = append(deleted, BisectMark{Ref: "refs/bisect/" + entry.Name(), Object: trimGitSpace(object)})
	}
	return deleted, true
}

// NextBisect chooses the next commit with Git's own bisection order. A
// skipped commit is passed over for the next best candidate.
func NextBisect(ctx context.Context, dir string, state BisectState) (BisectStep, error) {
	switch {
	case state.Bad == "" && len(state.Good) == 0:
		return BisectStep{Waiting: "status: waiting for both " + state.Old + " and " + state.New + " commits"}, nil
	case state.Bad == "":
		count := strconv.Itoa(len(state.Good)) + " " + state.Old + " commit"
		if len(state.Good) != 1 {
			count += "s"
		}
		return BisectStep{Waiting: "status: waiting for " + state.New + " commit, " + count + " known"}, nil
	case len(state.Good) == 0:
		return BisectStep{Waiting: "status: waiting for " + state.Old + " commit(s), " + state.New + " commit known"}, nil
	}
	revs := append([]string{state.Bad, "--not"}, state.Good...)
	revs = append(revs, bisectPathspec(state.Names)...)
	var step BisectStep
	out, code, err := gitexec.Run(ctx, dir, append([]string{"rev-list", "--bisect-vars"}, revs...), hermeticOpts(0))
	if err != nil {
		return step, err
	}
	if code != 0 {
		return step, fmt.Errorf("compute bisection: %s", bytes.TrimSpace(out))
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			vars[key] = strings.Trim(value, "'")
		}
	}
	step.Next = vars["bisect_rev"]
	// Git reports the commits left if the tested one turns out old.
	step.Remaining, _ = strconv.Atoi(vars["bisect_good"])
	step.Steps, _ = strconv.Atoi(vars["bisect_steps"])
	if step.Next == "" || step.Next == state.Bad {
		if all, _ := strconv.Atoi(vars["bisect_all"]); all <= 1 {
			return BisectStep{First: state.Bad}, nil
		}
	}
	skipped := map[string]bool{}
	for _, oid := range state.Skip {
		skipped[oid] = true
	}
	if !skipped[step.Next] {
		return step, nil
	}
	var order []string
	if err := bisectLines(ctx, dir, append([]string{"rev-list", "--bisect-all"}, revs...), func(line string) error {
		oid, _, _ := strings.Cut(line, " ")
		order = append(order, oid)
		return nil
	}); err != nil {
		return step, err
	}
	for _, oid := range order {
		if oid != state.Bad && !skipped[oid] {
			// Git counts what remains if this commit turns out old: the
			// candidates it does not reach.
			reach := append([]string{"rev-list", "--count", oid, "--not"}, state.Good...)
			out, err := restoreGit(ctx, dir, hermeticOpts(0), append(reach, bisectPathspec(state.Names)...)...)
			if err != nil {
				return step, err
			}
			reaches, _ := strconv.Atoi(strings.TrimSpace(string(out)))
			all, _ := strconv.Atoi(vars["bisect_all"])
			step.Next, step.Remaining = oid, all-reaches-1
			return step, nil
		}
	}
	step.Next = ""
	for _, oid := range order {
		if oid == state.Bad || skipped[oid] {
			step.Candidates = append(step.Candidates, oid)
		}
	}
	return step, nil
}

// bisectLines yields each nonempty line of a Git listing.
func bisectLines(ctx context.Context, dir string, args []string, yield func(string) error) error {
	out, err := restoreGit(ctx, dir, hermeticOpts(0), args...)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" {
			if err := yield(line); err != nil {
				return err
			}
		}
	}
	return nil
}

// bisectPathspec decodes the single-quoted words BISECT_NAMES records, where
// a quote inside a word is written as '\”.
func bisectPathspec(names string) []string {
	var words []string
	var word strings.Builder
	quoted, inWord := false, false
	for i := 0; i < len(names); i++ {
		c := names[i]
		switch {
		case quoted && c == '\'':
			quoted = false
		case quoted:
			word.WriteByte(c)
		case c == '\'':
			quoted, inWord = true, true
		case c == '\\' && i+1 < len(names):
			i++
			word.WriteByte(names[i])
		case c == ' ' && inWord:
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}

// QuoteWords quotes words the way Git does, for a shell and for the files of a bisect.
func QuoteWords(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

var commitSubjectCache sync.Map // string -> string

// BisectStart names what a session returns to: the current branch, or the
// commit HEAD is detached at.
func BisectStart(ctx context.Context, dir string) (string, error) {
	if ctx.Err() == nil {
		if repo, err := gitrepo.Discover(dir); err == nil && repo.GitDir != "" {
			if line, err := readHead(repo); err == nil {
				if ref, ok := headSymref(line); ok {
					if branch, ok := strings.CutPrefix(ref, branchRefPrefix); ok && branch != "" {
						return branch, nil
					}
				} else if validObjectID(line) {
					kind, _, ok, lErr := readLooseGitObject(dir, line)
					if lErr != nil {
						return "", lErr
					}
					if ok && kind == "commit" {
						return line, nil
					}
				}
			}
		}
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"symbolic-ref", "-q", "--short", "HEAD"}, hermeticOpts(0))
	if err != nil {
		return "", err
	}
	if code == 0 {
		return gitLine(out), nil
	}
	return resolveCommit(ctx, dir, "HEAD")
}

// CommitSubject is a commit's subject line as bisect prints it.
func CommitSubject(ctx context.Context, dir, oid string) (string, error) {
	if validObjectID(oid) && ctx.Err() == nil {
		if cached, ok := commitSubjectCache.Load(oid); ok {
			return cached.(string), nil
		}
	}
	out, err := restoreGit(ctx, dir, hermeticOpts(0), "log", "-1", "--format=%s", oid, "--")
	subject := strings.TrimSuffix(string(out), "\n")
	if err == nil && validObjectID(oid) {
		commitSubjectCache.Store(oid, subject)
	}
	return subject, err
}

// ResolveBisectCommit resolves a bisect operand to its commit.
func ResolveBisectCommit(ctx context.Context, dir, rev string) (string, error) {
	return ResolveOptionalObject(ctx, dir, rev+"^{commit}")
}
