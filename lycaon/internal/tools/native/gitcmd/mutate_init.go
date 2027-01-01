package gitcmd

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func runInit(ctx context.Context, p Prepared, tc tools.ToolContext, out *meteredOutput, stderr io.Writer) (toolcontract.ProducerResult, error) {
	dir, status, err := resolveCommandDir(ctx, p, stderr, false)
	if err != nil || status != 0 {
		return settle(status, err, p.command.spec.Name)
	}
	target := dir
	args := p.Argv.Operands().Values()
	if len(args) == 1 {
		target = args[0]
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
	}
	bound, err := p.paths.Bind(ctx, target, true)
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	// Git records its own files in .git. A new folder, and a bare repository's
	// files, are changes of the project.
	if _, statErr := os.Lstat(bound.Resolved.Abs); statErr != nil || has(p.Argv, "--bare") {
		if refused := tc.RefusedProjectChange(bound.Resolved.Abs); refused != nil {
			return settleMutationError(refused, toolcontract.EffectNone)
		}
	}
	ctx, done, err := bindTargetLaunch(ctx, p, tc, writeRoot(bound.Resolved.Abs))
	if err != nil {
		return settleMutationError(err, toolcontract.EffectNone)
	}
	failed := true
	defer func() { done(failed) }()
	options := []string{}
	if has(p.Argv, "-q") {
		options = append(options, "-q")
	}
	if branch, ok := optionValue(p.Argv, "-b"); ok {
		options = append(options, "-b", branch)
	}
	if has(p.Argv, "--bare") {
		options = append(options, "--bare")
	}
	gitTarget := ""
	if len(args) == 1 {
		gitTarget = bound.Resolved.Abs
	}
	diagnostics, code, err := p.owners.Git.InitCommand(ctx, dir, gitTarget, p.command.config, options, out)
	failed = err != nil || code != 0 || out.err != nil
	if out.err != nil {
		return settleMutationError(out.err, toolcontract.EffectUnknown)
	}
	if len(diagnostics) > 0 {
		_, _ = stderr.Write(diagnostics)
	}
	if err != nil {
		return settleGitError(err, stderr, toolcontract.EffectUnknown)
	}
	if code != 0 {
		return toolcontract.ProducerResult{Status: code, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectUnknown}, nil
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
}
