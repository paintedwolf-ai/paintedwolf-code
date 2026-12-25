package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func invokeMutation(ctx context.Context, p Prepared, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	stderr := streams.Error
	if stderr == nil {
		stderr = io.Discard
	}
	out := &meteredOutput{ctx: ctx, w: streams.Output, maximum: p.owners.limit("stream_bytes")}
	if out.w == nil {
		out.w = io.Discard
	}
	spec := p.command.spec
	ctx = gitstate.OnUnrecorded(ctx, func(error) {
		if out := tc.Effects.Out; out != nil {
			out.Facts = out.Facts.WithFeedback(policycode.GitChangeNotInHistory, map[string]any{"detail": spec.Name}, nil)
		}
	})
	if p.operationMode.ReadOnly {
		status, err := p.run(ctx, tc, streams)
		return settle(status, err, spec.Name)
	}
	switch spec.Name {
	case "git init":
		return runInit(ctx, p, tc, out, stderr)
	case "git clone":
		return runClone(ctx, p, tc, out, stderr)
	case "git apply":
		return runApply(ctx, p, tc, streams, out, stderr)
	}
	write := spec.Name != "git ls-remote" && !spec.ReadsOnly()
	dir, repo, status, err := resolveCommandRepo(ctx, p, tc, stderr, write)
	if err != nil || status != 0 {
		return settle(status, err, spec.Name)
	}
	if write {
		if _, err := p.paths.Bind(ctx, repo.Root, true); err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		// Refs and repository metadata are changes the file-change review never
		// sees, so access prepared for that review cannot authorise them.
		if projectpaths.ReliesOnPreparedAccess(tc, repo.Root) {
			return settleMutationError(&toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": repo.Root}}, toolcontract.EffectNone)
		}
	}
	scopedTC := withRepoRoot(tc, repo.Root)
	if spec.Name == "git worktree" {
		return runWorktree(ctx, p, tc, dir, repo, stderr)
	}
	var res toolcontract.ProducerResult
	switch spec.Name {
	case "git rm", "git mv":
		res, err = runFileMutation(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git add":
		res, err = runAdd(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git commit":
		res, err = runCommit(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git restore":
		res, err = runRestore(ctx, p, scopedTC, dir, repo, stderr)
	case "git checkout":
		res, err = runCheckout(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git switch":
		res, err = runSwitch(ctx, p, scopedTC, out, stderr)
	case "git merge":
		res, err = runMerge(ctx, p, scopedTC, out, stderr)
	case "git cherry-pick":
		res, err = runSequence(ctx, p, scopedTC, "cherry-pick", out, stderr)
	case "git revert":
		res, err = runSequence(ctx, p, scopedTC, "revert", out, stderr)
	case "git rebase":
		res, err = runRebase(ctx, p, scopedTC, out, stderr)
	case "git stash":
		res, err = runStash(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git reset":
		res, err = runReset(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git clean":
		res, err = runClean(ctx, p, scopedTC, dir, repo, out, stderr)
	case "git fetch":
		res, err = runNetwork(ctx, p, scopedTC, repo, out, stderr, toolcontract.EffectCompleted)
	case "git push":
		res, err = runNetwork(ctx, p, scopedTC, repo, out, stderr, toolcontract.EffectCompleted)
	case "git ls-remote":
		res, err = runNetwork(ctx, p, scopedTC, repo, out, stderr, toolcontract.EffectNone)
	case "git pull":
		res, err = runPull(ctx, p, scopedTC, repo, out, stderr)
	case "git bisect", "git bisect start", "git bisect skip", "git bisect run", "git bisect reset",
		"git bisect log", "git bisect terms", "git bisect visualize", "git bisect view":
		res, err = runBisect(ctx, p, scopedTC, repo, out, stderr)
	default:
		return settleMutationError(fmt.Errorf("unhandled git command %s", spec.Name), toolcontract.EffectNone)
	}
	if err == nil && res.Status == 0 {
		tc.RecordCheckoutUsed(context.WithoutCancel(ctx), repo.Root, p.activityID(tc))
	}
	return res, err
}

func runAdd(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	mode := ""
	if has(p.Argv, "-A") {
		mode = "all"
	} else if has(p.Argv, "-u") {
		mode = "update"
	}
	paths, err := repoRelPaths(ctx, p, dir, repo.Root, p.Argv.Operands().Values())
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	mut := p.mutations()
	result, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "add", Mode: mode, Paths: paths})
	if err == nil {
		recordStaged(p.owners, tc.ChatSessionID(), repo.Root, append(append([]string{}, result.Paths...), paths...))
	}
	return settleOperate(ctx, p, result, out, stderr, has(p.Argv, "-q"), err)
}

func runCommit(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	var parts []string
	for _, opt := range p.Argv.Options("-m") {
		for _, v := range opt.Values {
			if s := strings.TrimSpace(v.Value); s != "" {
				parts = append(parts, s)
			}
		}
	}
	msg := strings.Join(parts, "\n\n")
	mut := p.mutations()
	var edited []string
	if has(p.Argv, "-a") {
		var err error
		if edited, err = editedTracked(ctx, p, repo.Root); err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
	}
	if !has(p.Argv, "--amend") && len(p.Argv.Operands()) == 0 {
		if _, err := os.Stat(filepath.Join(repo.GitDir, "MERGE_HEAD")); err == nil {
			res, opErr := mut.Operate(ctx, tc, git.OperationRequest{Kind: "merge", Action: "continue", Message: msg, Paths: edited})
			if opErr == nil && res.Status == git.OperationCompleted {
				clearStaged(p.owners, tc.ChatSessionID(), repo.Root)
			}
			return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), opErr)
		}
		if seq := activeSequence(repo.GitDir); seq != "" {
			res, opErr := mut.Operate(ctx, tc, git.OperationRequest{Kind: seq, Action: "continue", Paths: edited})
			if opErr == nil && res.Status == git.OperationCompleted {
				clearStaged(p.owners, tc.ChatSessionID(), repo.Root)
			}
			return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), opErr)
		}
	}
	if msg == "" {
		if !has(p.Argv, "--amend") {
			return settleMutationError(operandInvalid(p.command.spec, "--no-edit", "--amend or an active merge/sequence"), toolcontract.EffectNone)
		}
		var buf bytes.Buffer
		if _, code, err := (git.CommandReader{}).ReadCommand(ctx, repo.Root, []string{"log", "-1", "--format=%B", "HEAD"}, nil, &buf); err != nil || code != 0 {
			return settleGitError(fmt.Errorf("cannot read HEAD commit message"), stderr, toolcontract.EffectNone)
		}
		msg = strings.TrimSpace(buf.String())
	}
	paths, err := repoRelPaths(ctx, p, dir, repo.Root, p.Argv.Operands().Values())
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	staged := append(sessionStaged(p.owners, tc.ChatSessionID(), repo.Root), edited...)
	hash, staging, err := mut.Commit(ctx, tc, native.GitCommitRequest{Message: msg, Paths: paths, Staged: staged, Amend: has(p.Argv, "--amend"),
		IdentityName: p.command.configValue("user.name"), IdentityEmail: p.command.configValue("user.email")})
	if err != nil {
		var cf *git.CommitFailed
		if errors.As(err, &cf) {
			writeLine(stderr, cf.Output)
			code := max(cf.ExitCode, 1)
			return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
		}
		certainty := toolcontract.EffectNone
		if hash != "" {
			certainty = toolcontract.EffectCompleted
		}
		return settleGitError(err, stderr, certainty)
	}
	unstageRecorded(p.owners, tc.ChatSessionID(), repo.Root, staging.Paths)
	if !has(p.Argv, "-q") {
		branch, _ := p.owners.Git.Branch(ctx, repo.Root)
		if branch == "" {
			branch = "detached HEAD"
		}
		subject, _, _ := strings.Cut(msg, "\n")
		_, _ = fmt.Fprintf(out, "[%s %s] %s\n", branch, shortSHA(hash), subject)
		if out.err != nil {
			return settleMutationError(out.err, toolcontract.EffectCompleted)
		}
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
}

// editedTracked lists the tracked files whose content on disk is not staged,
// which commit -a adds.
func editedTracked(ctx context.Context, p Prepared, root string) ([]string, error) {
	if err := p.prepareWorktree(ctx); err != nil {
		return nil, err
	}
	status, err := p.owners.Git.Status(ctx, root)
	if err != nil {
		return nil, err
	}
	var edited []string
	for _, f := range status.Files {
		if len(f.Status) >= 2 && f.Status[1] != ' ' && f.Status[1] != '?' && f.Status[1] != '!' {
			edited = append(edited, f.Path)
		}
	}
	return edited, nil
}

func runRestore(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, stderr io.Writer) (toolcontract.ProducerResult, error) {
	source, _ := optionValue(p.Argv, "-s")
	staged := has(p.Argv, "-S")
	worktree := has(p.Argv, "-W")
	paths, err := expandRestorePaths(ctx, p, dir, repo.Root, p.Argv.Operands().Values(), source)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	if len(paths) == 0 {
		return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
	}
	mut := p.mutations()
	restored, err := mut.Restore(ctx, tc, git.GitRestoreOpts{Paths: paths, Source: source, Staged: staged, Worktree: worktree})
	if err != nil {
		return settleRestoreError(err, stderr)
	}
	if staged {
		unstageRecorded(p.owners, tc.ChatSessionID(), repo.Root, restored)
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
}

func runCheckout(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	before, after := p.command.beforeDash, p.command.afterDash
	var req git.OperationRequest
	switch {
	case has(p.Argv, "-b"):
		branch, _ := optionValue(p.Argv, "-b")
		req = git.OperationRequest{Kind: "checkout", Branch: branch, Create: true, Ref: firstOrEmpty(before)}
	case has(p.Argv, "--detach"):
		ref := firstOrEmpty(before)
		if ref == "" {
			ref = "HEAD"
		}
		req = git.OperationRequest{Kind: "checkout", Action: "detach", Ref: ref}
	case p.Argv.EndOfOptions && len(after) > 0:
		if len(before) > 1 {
			return settleMutationError(operandInvalid(p.command.spec, before[1], "at most one REF before --"), toolcontract.EffectNone)
		}
		paths, err := repoRelPaths(ctx, p, dir, repo.Root, after)
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		req = git.OperationRequest{Kind: "checkout", Action: "paths", Ref: firstOrEmpty(before), Paths: paths}
	case len(before) == 1 && before[0] == ".":
		req = git.OperationRequest{Kind: "checkout", Action: "paths", Paths: []string{"."}}
	case len(before) == 1:
		target := before[0]
		if entries, err := p.owners.Git.RevParse(ctx, repo.Root, []string{"refs/heads/" + target}); err == nil && len(entries) > 0 {
			req = git.OperationRequest{Kind: "checkout", Branch: target}
		} else if ok, _ := p.owners.Git.CommitExists(ctx, repo.Root, target); ok {
			req = git.OperationRequest{Kind: "checkout", Action: "detach", Ref: target}
		} else {
			req = git.OperationRequest{Kind: "checkout", Branch: target}
		}
	default:
		return settleMutationError(operandInvalid(p.command.spec, before[1], "-- before PATH operands"), toolcontract.EffectNone)
	}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, req)
	return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), err)
}

func runSwitch(ctx context.Context, p Prepared, tc tools.ToolContext, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	ops := p.Argv.Operands().Values()
	var req git.OperationRequest
	switch {
	case has(p.Argv, "-c"):
		branch, _ := optionValue(p.Argv, "-c")
		req = git.OperationRequest{Kind: "checkout", Branch: branch, Create: true, Ref: firstOrEmpty(ops)}
	case has(p.Argv, "--detach"):
		ref := firstOrEmpty(ops)
		if ref == "" {
			ref = "HEAD"
		}
		req = git.OperationRequest{Kind: "checkout", Action: "detach", Ref: ref}
	default:
		req = git.OperationRequest{Kind: "checkout", Branch: ops[0]}
	}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, req)
	return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), err)
}

func runMerge(ctx context.Context, p Prepared, tc tools.ToolContext, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	action := ""
	if has(p.Argv, "--continue") {
		action = "continue"
	} else if has(p.Argv, "--abort") {
		action = "abort"
	}
	mode := ""
	switch {
	case has(p.Argv, "--ff"):
		mode = "ff"
	case has(p.Argv, "--no-ff"):
		mode = "no_ff"
	case has(p.Argv, "--ff-only"):
		mode = "ff_only"
	}
	msg, _ := optionValue(p.Argv, "-m")
	req := git.OperationRequest{Kind: "merge", Action: action, Mode: mode, NoCommit: has(p.Argv, "--no-commit"), Message: msg, Ref: firstOrEmpty(p.Argv.Operands().Values())}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, req)
	return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), err)
}
