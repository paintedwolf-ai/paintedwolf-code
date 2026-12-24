package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
)

// PullJoin is how a pull joins two sides that both have commits of their own.
type PullJoin string

const (
	// PullBySettings follows the person's and the repository's Git settings.
	PullBySettings PullJoin = ""
	PullByMerge    PullJoin = "merge"
	PullByRebase   PullJoin = "rebase"
)

// PullOptions are what the caller of a pull asked for.
type PullOptions struct {
	Join PullJoin
	// FastForwardOnly refuses to join diverged sides, whatever Join says.
	FastForwardOnly bool
}

// PullDiverged is a pull whose two sides both have commits of their own,
// where neither the caller nor a setting says how to join them.
type PullDiverged struct {
	// Branch is empty when no branch is checked out.
	Branch, Remote, RemoteBranch string
	Ahead, Behind                int
	// Setting is the "key=value" that asks for a join a pull cannot do here.
	Setting string
}

func (e *PullDiverged) Error() string {
	return fmt.Sprintf("Git pull needs a way to join %d and %d commits", e.Ahead, e.Behind)
}
func (e *PullDiverged) Code() policycode.Code { return policycode.GitPullDiverged }

// Data are the facts the refusal's copy is written from.
func (e *PullDiverged) Data() map[string]any {
	return map[string]any{
		"git_pull_branch": e.Branch, "git_pull_remote": e.Remote, "git_pull_remote_branch": e.RemoteBranch,
		"git_pull_ahead": e.Ahead, "git_pull_behind": e.Behind, "git_pull_setting": e.Setting,
	}
}

// PlanPull decides, as Git's own pull does, how source joins the current
// branch: what the caller asked for, then branch.<name>.rebase, pull.rebase
// and pull.ff.
func (m *Manager) PlanPull(ctx context.Context, dir string, source PullSource, operands []string, asked PullOptions) (OperationRequest, error) {
	if asked.FastForwardOnly {
		return source.merge("ff_only"), nil
	}
	ahead, behind, err := pullDistance(ctx, dir, source.Commit)
	if err != nil {
		return OperationRequest{}, err
	}
	up, err := currentUpstream(ctx, dir)
	if err != nil {
		return OperationRequest{}, err
	}
	settings, err := gitexec.ReadUserSettings(ctx, dir)
	if err != nil {
		return OperationRequest{}, err
	}
	fastForward, err := fastForwardSetting(settings, "pull.ff")
	if err != nil {
		return OperationRequest{}, err
	}
	join, unsupported := asked.Join, ""
	if join == PullBySettings {
		if fastForward == "ff_only" {
			return source.merge(fastForward), nil
		}
		if join, unsupported, err = joinSetting(settings, up.Branch); err != nil {
			return OperationRequest{}, err
		}
	} else if fastForward == "ff_only" {
		// An explicit join outranks the setting.
		fastForward = "ff"
	}
	if ahead > 0 && behind > 0 && (unsupported != "" || join == PullBySettings && fastForward == "") {
		return OperationRequest{}, divergedPull(up, operands, ahead, behind, unsupported)
	}
	switch {
	case join == PullByRebase && ahead == 0:
		return source.merge("ff_only"), nil
	case join == PullByRebase:
		return OperationRequest{Kind: "rebase", Ref: source.Commit, Pull: true}, nil
	case fastForward == "":
		if fastForward, err = fastForwardSetting(settings, "merge.ff"); err != nil {
			return OperationRequest{}, err
		}
	}
	return source.merge(fastForward), nil
}

func (s PullSource) merge(mode string) OperationRequest {
	return OperationRequest{Kind: "merge", Mode: mode, Ref: s.Commit, Message: "Merge " + s.Label, Pull: true}
}

func divergedPull(up Upstream, operands []string, ahead, behind int, unsupported string) *PullDiverged {
	diverged := &PullDiverged{Branch: up.Branch, Remote: up.Remote, Ahead: ahead, Behind: behind, Setting: unsupported}
	if len(up.Branches) > 0 {
		diverged.RemoteBranch = up.Branches[0]
	}
	if len(operands) > 0 {
		diverged.Remote = operands[0]
	}
	if len(operands) > 1 {
		source, _, _ := strings.Cut(strings.TrimPrefix(operands[1], "+"), ":")
		diverged.RemoteBranch = strings.TrimPrefix(source, "refs/heads/")
	}
	return diverged
}

// pullDistance counts the commits only HEAD has and those only commit has.
func pullDistance(ctx context.Context, dir, commit string) (ahead, behind int, err error) {
	state, err := readRepositoryMetadata(ctx, dir)
	if err != nil {
		return 0, 0, err
	}
	if state.Head == "" {
		return 0, 1, nil
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"rev-list", "--left-right", "--count", gitargv.EndOfOptions, state.Head + "..." + commit}, hermeticOpts(0))
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(out))
	if code != 0 || len(fields) != 2 {
		return 0, 0, fmt.Errorf("compare with the pulled commit: %s", strings.TrimSpace(string(out)))
	}
	if ahead, err = strconv.Atoi(fields[0]); err != nil {
		return 0, 0, err
	}
	behind, err = strconv.Atoi(fields[1])
	return ahead, behind, err
}

// joinSetting reads the setting that names a join. unsupported is the setting
// when it asks for one that a pull cannot do without a person at the terminal
// or that would rewrite merges.
func joinSetting(settings map[string]gitexec.ConfigValue, branch string) (join PullJoin, unsupported string, err error) {
	keys := []string{"pull.rebase"}
	if branch != "" {
		keys = []string{"branch." + branch + ".rebase", "pull.rebase"}
	}
	for _, key := range keys {
		value, ok := settings[key]
		if !ok {
			continue
		}
		if rebase, ok := configBool(value); ok {
			if rebase {
				return PullByRebase, "", nil
			}
			return PullByMerge, "", nil
		}
		switch value.Text {
		case "merges", "m", "interactive", "i":
			return PullBySettings, key + "=" + value.Text, nil
		}
		return "", "", &PullFailed{Reason: "invalid value for " + key + ": " + value.Text}
	}
	return PullBySettings, "", nil
}

// fastForwardSetting reads pull.ff or merge.ff as a merge mode; "" is unset.
func fastForwardSetting(settings map[string]gitexec.ConfigValue, key string) (string, error) {
	value, ok := settings[key]
	if !ok {
		return "", nil
	}
	if allowed, ok := configBool(value); ok {
		if allowed {
			return "ff", nil
		}
		return "no_ff", nil
	}
	if value.Text == "only" {
		return "ff_only", nil
	}
	return "", &PullFailed{Reason: "invalid value for " + key + ": " + value.Text}
}

// configBool reads a Git boolean; a key without a value is true.
func configBool(value gitexec.ConfigValue) (truth, ok bool) {
	if !value.Set {
		return true, true
	}
	switch strings.ToLower(value.Text) {
	case "true", "yes", "on":
		return true, true
	case "false", "no", "off", "":
		return false, true
	}
	number, err := strconv.Atoi(value.Text)
	return number != 0, err == nil
}

// PullFailed carries Git's own reason.
type PullFailed struct{ Reason string }

func (e *PullFailed) Error() string { return "git pull failed: " + e.Reason }

// pullFailed keeps Git's sentences and drops its labels and its hints, which
// name terminal commands.
func pullFailed(output []byte) *PullFailed {
	var kept []string
	for line := range strings.Lines(string(output)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "hint:") {
			continue
		}
		for _, label := range []string{"fatal: ", "error: "} {
			line = strings.TrimPrefix(line, label)
		}
		kept = append(kept, line)
	}
	return &PullFailed{Reason: strings.Join(kept, "\n")}
}

// joinPull runs a planned pull in a person's checkout. A conflict takes the
// join back, so nothing is left half done.
func joinPull(ctx context.Context, dir string, req OperationRequest) error {
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return ErrNotRepository
	}
	before, err := operationInProgress(repo)
	if err != nil {
		return err
	}
	if err := refuseReplacingUntracked(ctx, dir, req); err != nil {
		return err
	}
	plan, err := planOperation(ctx, dir, req)
	if err != nil {
		return err
	}
	opts := plan.opts
	opts.Timeout = 0
	opts.ExtraConfig = nil
	for _, entry := range plan.opts.ExtraConfig {
		// A review reads large files as pointers; a pull writes them.
		if !strings.HasPrefix(entry, "filter.lfs.") {
			opts.ExtraConfig = append(opts.ExtraConfig, entry)
		}
	}
	out, code, err := gitexec.Run(ctx, dir, plan.args, opts)
	if err != nil {
		return err
	}
	if code == 0 {
		return nil
	}
	after, err := operationInProgress(repo)
	if err != nil {
		return errors.Join(pullFailed(out), err)
	}
	if before != "" || after == "" {
		return pullFailed(out)
	}
	paths, pathsErr := gitPaths(ctx, dir, "diff", "--name-only", "--diff-filter=U", "-z", "--")
	undone, code, err := gitexec.Run(ctx, dir, []string{after, "--abort"}, opts)
	if err != nil || code != 0 {
		return errors.Join(pullFailed(out), fmt.Errorf("take the %s back: %s", after, strings.TrimSpace(string(undone))), err)
	}
	if pathsErr != nil || len(paths) == 0 {
		return pullFailed(out)
	}
	return &MergeConflictError{Paths: paths}
}

// refuseReplacingUntracked stops a join that would write over a file Git does
// not track. Git itself protects such a file only while it is not ignored, and
// taking the join back would then delete it.
func refuseReplacingUntracked(ctx context.Context, dir string, req OperationRequest) error {
	state, err := readRepositoryMetadata(ctx, dir)
	if err != nil {
		return err
	}
	args := []string{"ls-tree", "-r", "--name-only", "-z", req.Ref}
	if state.Head != "" {
		args = []string{"diff-tree", "-r", "--name-only", "--no-renames", "--diff-filter=A", "-z", state.Head, req.Ref, "--"}
	}
	arriving, err := gitPaths(ctx, dir, args...)
	if err != nil {
		return err
	}
	var replaced []string
	for _, path := range arriving {
		if occupied(dir, path) {
			replaced = append(replaced, path)
		}
	}
	if len(replaced) == 0 {
		return nil
	}
	if replaced, err = writtenByJoin(ctx, dir, state.Head, req, replaced); err != nil {
		return err
	}
	tracked, err := gitPaths(ctx, dir, "ls-files", "-z")
	if err != nil {
		return err
	}
	// Where names ignore case, a tracked file can occupy the arriving name.
	names := map[string]bool{}
	for _, path := range tracked {
		names[strings.ToLower(path)] = true
	}
	replaced = slices.DeleteFunc(replaced, func(path string) bool { return names[strings.ToLower(path)] })
	if len(replaced) == 0 {
		return nil
	}
	return &PullFailed{Reason: "these files are not tracked here, and the pull would replace them. Move them, then pull again:\n" + strings.Join(replaced, "\n")}
}

// writtenByJoin keeps the paths a join writes. A rebase first checks out
// everything the other side holds; a merge leaves alone what only this side
// removed.
func writtenByJoin(ctx context.Context, dir, head string, req OperationRequest, paths []string) ([]string, error) {
	if req.Kind == "rebase" || head == "" {
		return paths, nil
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"merge-base", head, req.Ref}, hermeticOpts(0))
	if err != nil || code != 0 {
		// Without a common commit everything on the other side is new.
		return paths, err
	}
	changed, err := gitPaths(ctx, dir, "diff-tree", "-r", "--name-only", "--no-renames", "--diff-filter=d", "-z", strings.TrimSpace(string(out)), req.Ref, "--")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(paths, func(path string) bool { return !slices.Contains(changed, path) }), nil
}

// occupied reports a file at path, or one where a folder above it must be.
func occupied(dir, path string) bool {
	for at := range len(path) {
		if path[at] != '/' {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(path[:at])))
		if err != nil {
			return false
		}
		if !info.IsDir() {
			return true
		}
	}
	_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(path)))
	return err == nil
}

// operationInProgress names the merge or sequence the repository has open.
func operationInProgress(repo gitrepo.Repo) (string, error) {
	if _, err := os.Lstat(filepath.Join(repo.GitDir, "MERGE_HEAD")); err == nil {
		return "merge", nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return sequenceInProgress(repo)
}
