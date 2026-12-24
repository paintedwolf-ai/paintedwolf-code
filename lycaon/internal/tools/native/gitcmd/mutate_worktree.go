package gitcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func runStash(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	before, after := p.command.beforeDash, p.command.afterDash
	sub := "push"
	rest := before
	if len(before) > 0 {
		switch before[0] {
		case "push", "save", "apply", "pop", "drop":
			sub = before[0]
			rest = before[1:]
		}
	}
	mut := p.mutations()
	quiet := has(p.Argv, "-q")
	switch sub {
	case "apply", "drop":
		id := firstOrDefault(rest, "stash@{0}")
		res, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "stash", Action: sub, Ref: id, ReinstateIndex: has(p.Argv, "--index")})
		if err == nil && !quiet && sub == "drop" && res.Status == git.OperationCompleted && strings.TrimSpace(res.Diagnostics) == "" {
			_, _ = fmt.Fprintf(out, "Dropped %s (%s)\n", id, res.Before.Stash)
		}
		return settleOperate(ctx, p, res, out, stderr, quiet, err)
	case "pop":
		id := firstOrDefault(rest, "stash@{0}")
		applied, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "stash", Action: "apply", Ref: id, ReinstateIndex: has(p.Argv, "--index")})
		if err != nil || !applied.Status.Succeeded() {
			return settleOperate(ctx, p, applied, out, stderr, quiet, err)
		}
		dropped, dropErr := mut.Operate(ctx, tc, git.OperationRequest{Kind: "stash", Action: "drop", Ref: id})
		if dropErr != nil {
			reportPlacedFiles(ctx, applied)
			return settleGitError(dropErr, stderr, toolcontract.EffectCompleted)
		}
		if !quiet && strings.TrimSpace(dropped.Diagnostics) == "" {
			_, _ = fmt.Fprintf(out, "Dropped %s (%s)\n", id, applied.Before.Stash)
		}
		return settleOperate(ctx, p, applied, out, stderr, quiet, nil)
	default:
		includeUntracked := has(p.Argv, "-u")
		rawPaths := append(append([]string{}, rest...), after...)
		paths, err := expandStashPaths(ctx, p, dir, repo.Root, rawPaths, includeUntracked)
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		if len(paths) == 0 {
			if !quiet {
				_, _ = io.WriteString(out, "No local changes to save\n")
			}
			return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
		}
		msg, _ := optionValue(p.Argv, "-m")
		res, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "stash", Action: "save", Message: msg, IncludeUntracked: includeUntracked, Paths: paths})
		if res.Attempted {
			// The files it puts back come from the store it has just filled.
			reportStoredFiles(ctx, res.Paths)
		}
		if err == nil && res.Status == git.OperationCompleted {
			unstageRecorded(p.owners, tc.ChatSessionID(), repo.Root, paths)
			if !quiet && strings.TrimSpace(res.Diagnostics) == "" {
				_, _ = fmt.Fprintf(out, "Saved working directory and index state (%s)\n", shortSHA(res.After.Stash))
			}
		}
		return settleOperate(ctx, p, res, out, stderr, quiet, err)
	}
}

func runReset(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	mode := ""
	for _, m := range []string{"soft", "mixed", "hard", "keep", "merge"} {
		if has(p.Argv, "--"+m) {
			mode = m
			break
		}
	}
	before, after := p.command.beforeDash, p.command.afterDash
	var ref string
	var rawPaths []string
	switch {
	case p.Argv.EndOfOptions:
		if len(before) > 1 {
			return settleMutationError(operandInvalid(p.command.spec, before[1], "at most one REF before --"), toolcontract.EffectNone)
		}
		ref = firstOrEmpty(before)
		rawPaths = after
	case len(before) == 0:
		ref = "HEAD"
	case mode == "soft" || mode == "hard" || mode == "keep" || mode == "merge":
		if len(before) > 1 {
			return settleMutationError(operandInvalid(p.command.spec, before[1], "at most one REF with --"+mode), toolcontract.EffectNone)
		}
		ref = before[0]
	case len(before) == 1:
		if ok, _ := p.owners.Git.CommitExists(ctx, repo.Root, before[0]); ok {
			ref = before[0]
		} else {
			rawPaths = before
		}
	default:
		rawPaths = before
	}
	if len(rawPaths) > 0 && mode != "" && mode != "mixed" {
		return settleMutationError(operandInvalid(p.command.spec, rawPaths[0], "cannot combine --"+mode+" with paths"), toolcontract.EffectNone)
	}
	paths, err := repoRelPaths(ctx, p, dir, repo.Root, rawPaths)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "reset", Mode: mode, Ref: ref, Paths: paths})
	if err == nil {
		if len(paths) > 0 {
			unstageRecorded(p.owners, tc.ChatSessionID(), repo.Root, paths)
		} else if mode != "soft" {
			clearStaged(p.owners, tc.ChatSessionID(), repo.Root)
		}
	}
	return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), err)
}

func runClean(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	mode := ""
	if has(p.Argv, "-d") {
		mode = "dirs"
	}
	paths, err := repoRelPaths(ctx, p, dir, repo.Root, p.Argv.Operands().Values())
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "clean", Mode: mode, Paths: paths})
	return settleOperate(ctx, p, res, out, stderr, has(p.Argv, "-q"), err)
}

func runWorktree(ctx context.Context, p Prepared, tc tools.ToolContext, dir string, repo gitrepo.Repo, stderr io.Writer) (toolcontract.ProducerResult, error) {
	ops := p.Argv.Operands().Values()
	switch ops[0] {
	case "add":
		branch, _ := optionValue(p.Argv, "-b")
		target := ops[1]
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		bound, err := p.paths.Bind(ctx, target, true)
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		ctx, done, err := bindTargetLaunch(ctx, p, tc, writeRoot(bound.Resolved.Abs))
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		failed := true
		defer func() { done(failed) }()
		baseRef := ""
		if len(ops) == 3 {
			baseRef = ops[2]
		}
		_, statErr := os.Lstat(bound.Resolved.Abs)
		addErr := p.owners.Git.AddWorktree(ctx, repo.Root, bound.Resolved.Abs, branch, baseRef)
		if addErr == nil || errors.Is(statErr, fs.ErrNotExist) {
			reportPlacedTree(ctx, bound.Resolved.Abs)
		}
		failed = addErr != nil
		if addErr != nil {
			return settleGitError(addErr, stderr, toolcontract.EffectNone)
		}
		tc.RecordCheckoutCreated(context.WithoutCancel(ctx), bound.Resolved.Abs, p.activityID(tc))
	case "remove":
		target := ops[1]
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		bound, err := p.paths.Bind(ctx, target, true)
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		// Removing the directory's own entry writes its parent, as creating
		// it did.
		ctx, done, err := bindTargetLaunch(ctx, p, tc, filepath.Dir(bound.Resolved.Abs))
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		failed := true
		defer func() { done(failed) }()
		if err := p.prepareWorktree(ctx); err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		removeErr := p.owners.Git.RemoveWorktree(ctx, repo.Root, bound.Resolved.Abs)
		failed = removeErr != nil
		if removeErr != nil {
			return settleGitError(removeErr, stderr, toolcontract.EffectNone)
		}
		tc.NotifyCheckoutChange(context.WithoutCancel(ctx), repo.Root)
	case "prune":
		ctx, done, err := bindTargetLaunch(ctx, p, tc)
		if err != nil {
			return settleMutationError(err, toolcontract.EffectNone)
		}
		failed := true
		defer func() { done(failed) }()
		pruneErr := p.owners.Git.PruneWorktrees(ctx, repo.Root)
		failed = pruneErr != nil
		if pruneErr != nil {
			return settleGitError(pruneErr, stderr, toolcontract.EffectNone)
		}
		tc.NotifyCheckoutChange(context.WithoutCancel(ctx), repo.Root)
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
}

func runSequence(ctx context.Context, p Prepared, tc tools.ToolContext, kind string, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	action := sequenceAction(p.Argv)
	req := git.OperationRequest{Kind: kind, Action: action, NoCommit: has(p.Argv, "-n"), Refs: p.Argv.Operands().Values()}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, req)
	return settleOperate(ctx, p, res, out, stderr, false, err)
}

func runRebase(ctx context.Context, p Prepared, tc tools.ToolContext, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	action := sequenceAction(p.Argv)
	req := git.OperationRequest{Kind: "rebase", Action: action, Ref: firstOrEmpty(p.Argv.Operands().Values())}
	mut := p.mutations()
	res, err := mut.Operate(ctx, tc, req)
	return settleOperate(ctx, p, res, out, stderr, false, err)
}
