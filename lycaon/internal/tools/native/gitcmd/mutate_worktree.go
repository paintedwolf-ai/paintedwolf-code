package gitcmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/policycode"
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
	case "apply", "drop", "pop":
		id := firstOrDefault(rest, "stash@{0}")
		res, err := mut.Operate(ctx, tc, git.OperationRequest{Kind: "stash", Action: sub, Ref: id, ReinstateIndex: has(p.Argv, "--index")})
		if (res.Attempted || res.RehearsalFailed || err == nil) && (err != nil || !res.Status.Succeeded()) {
			stateStash(tc, sub, res)
		}
		return settleOperate(ctx, p, res, out, stderr, quiet, err)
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

// stateStash puts what an unfinished stash command did on the call's result.
func stateStash(tc tools.ToolContext, action string, result git.OperationResult) {
	out := tc.Effects.Out
	if out == nil {
		return
	}
	done := result.Stash
	var restore []string
	for _, command := range done.StoreCommands() {
		// The native stash command has no store action.
		restore = append(restore, "external -- "+command)
	}
	out.Facts = out.Facts.WithFeedback(policycode.GitStashUnfinished, map[string]any{
		"git_stash_unfinished":   true,
		"git_stash_rehearsal":    result.RehearsalFailed,
		"git_stash_unobserved":   result.Observation() == "unobserved",
		"git_stash_pop":          action == "pop",
		"git_stash_drop":         action == "drop",
		"git_stash_in_part":      done.Step == git.StashPartlyApplied,
		"git_stash_applied":      done.Applied(action),
		"git_stash_dropped":      done.Step == git.StashDropped,
		"git_stash_still_listed": done.Step == git.StashStillListed,
		"git_stash_drop_unknown": done.Step == git.StashDropUnknown,
		"git_stash_put_back":     done.PutBack,
		"git_stash_not_put_back": done.NotPutBack,
		"git_stash_restore":      restore,
	}, nil)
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
	default:
		_, commit, err := git.NamedCommit(ctx, repo.Root, before[0])
		if err != nil {
			return settleGitError(err, stderr, toolcontract.EffectNone)
		}
		_, statErr := os.Lstat(filepath.Join(dir, before[0]))
		switch {
		case commit && statErr == nil:
			return settleMutationError(operandInvalid(p.command.spec, before[0], "-- after a REF or before a PATH, because it names both"), toolcontract.EffectNone)
		case commit:
			ref, rawPaths = before[0], before[1:]
		default:
			rawPaths = before
		}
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
	if err == nil && res.Status.Succeeded() {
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
	operands := p.Argv.Operands().Values()
	if len(operands) == 0 {
		operands = []string{dir}
	}
	paths, err := repoRelPaths(ctx, p, dir, repo.Root, operands)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	if has(p.Argv, "-x") || has(p.Argv, "-X") {
		return cleanIgnored(ctx, p, tc, repo, paths, out, stderr)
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
		// A checkout is not reviewed file by file, so the whole folder answers here.
		if refused := tc.RefusedProjectChange(bound.Resolved.Abs); refused != nil {
			return settleMutationError(refused, toolcontract.EffectNone)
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
		addErr := p.owners.Git.AddWorktree(ctx, repo.Root, bound.Resolved.Abs, branch, baseRef)
		if fseffect.OutcomeOf(addErr) != fseffect.NotMade {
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
		if refused := tc.RefusedProjectChange(bound.Resolved.Abs); refused != nil {
			return settleMutationError(refused, toolcontract.EffectNone)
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
		removeErr := p.mutations().RemoveWorktree(ctx, tc, p.owners.Git, repo.Root, bound.Resolved)
		failed = removeErr != nil
		if removeErr != nil {
			return settleGitError(removeErr, stderr, toolcontract.EffectNone)
		}
		tc.NotifyCheckoutChange(context.WithoutCancel(ctx), repo.Root)
	case "prune":
		if err := p.owners.Git.PruneWorktrees(ctx, repo.Root); err != nil {
			return settleGitError(err, stderr, toolcontract.EffectNone)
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
