package command

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func (d *ProgramDispatcher) validateCandidateAlternative(ctx context.Context, baseReq commandprogram.OperationRequest, argv []string) (toolcontract.BoundOperation, commandprogram.ArgvReview, []string, bool) {
	bound, review, ok := d.validateCandidateInFrame(ctx, d.paths, baseReq, argv)
	if !ok {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, nil, false
	}
	freshPaths := d.paths.Fork()
	var cdOut strings.Builder
	if cdRes, cdErr := freshPaths.Invoke(ctx, commandprogram.OperationRequest{OperationID: "cd", Argv: valueFields([]string{"cd"})}, commandprogram.Streams{Output: &cdOut, Error: &cdOut}); cdErr != nil || cdRes.Status != 0 {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, nil, false
	}
	if filepath.Clean(d.paths.Cwd().Abs) == filepath.Clean(freshPaths.Cwd().Abs) {
		return bound, review, argv, true
	}
	rewrittenArgv, ok := rewriteCandidateForFreshFrame(d.paths, freshPaths, d.run.tc.Host.SessionScratchDir, argv, review)
	if !ok {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, nil, false
	}
	freshBound, freshReview, freshOK := d.validateCandidateInFrame(ctx, freshPaths, baseReq, rewrittenArgv)
	if !freshOK || !slices.Equal(freshReview.PathTargets, review.PathTargets) {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, nil, false
	}
	return freshBound, freshReview, rewrittenArgv, true
}

func rewriteCandidateForFreshFrame(current, fresh *projectpaths.ProgramPaths, scratchDir string, argv []string, review commandprogram.ArgvReview) ([]string, bool) {
	if len(review.PathTargets) == 0 || current == nil || fresh == nil {
		return nil, false
	}
	cwdAbs := current.Cwd().Abs
	freshRootAbs := fresh.Cwd().Abs
	rewritten := slices.Clone(argv)
	for _, target := range review.PathTargets {
		if target.Path == "" || target.Write || !filepath.IsAbs(target.Path) {
			return nil, false
		}
		freshSpelling := target.Path
		if rel, err := filepath.Rel(freshRootAbs, target.Path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			freshSpelling = filepath.ToSlash(rel)
		}
		matched := false
		for i := 1; i < len(rewritten); i++ {
			resolvedWord := resolveCandidatePathWord(cwdAbs, scratchDir, rewritten[i])
			if filepath.Clean(resolvedWord) == filepath.Clean(target.Path) {
				rewritten[i] = freshSpelling
				matched = true
				break
			}
		}
		if !matched {
			return nil, false
		}
	}
	return rewritten, true
}

func resolveCandidatePathWord(cwd, scratch, word string) string {
	if word == "" {
		return ""
	}
	if word == "@scratch" || strings.HasPrefix(word, "@scratch/") {
		rel := strings.TrimPrefix(strings.TrimPrefix(word, "@scratch"), "/")
		clean := filepath.Clean(rel)
		if scratch != "" && clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return filepath.Join(scratch, clean)
		}
		return word
	}
	if filepath.IsAbs(word) {
		return filepath.Clean(word)
	}
	return filepath.Clean(filepath.Join(cwd, filepath.FromSlash(word)))
}

func (d *ProgramDispatcher) validateCandidateInFrame(ctx context.Context, paths *projectpaths.ProgramPaths, baseReq commandprogram.OperationRequest, argv []string) (toolcontract.BoundOperation, commandprogram.ArgvReview, bool) {
	if len(argv) == 0 || argv[0] == "" || paths == nil {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	spec, native := d.run.commands[argv[0]]
	if !native || spec.Name == "external" {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	operation := d.natives[spec.Name]
	if operation.Prepare == nil {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	frameDispatch := *d
	frameDispatch.paths = paths
	fields := valueFields(argv)
	candidateReq := baseReq
	candidateReq.OperationID = spec.Name
	candidateReq.Argv = fields
	candidateReq.EffectMode = ""
	candidateReq.StreamPreparation = nil
	candidateReq.Invocation.Scope.Directory = paths.Cwd().Abs
	if (spec.Name == "git" || spec.Owner == "git") && len(d.run.baseEnv) > 0 && len(candidateReq.Environment) > 0 {
		var explicit []string
		for _, entry := range candidateReq.Environment {
			if !slices.Contains(d.run.baseEnv, entry) {
				explicit = append(explicit, entry)
			}
		}
		candidateReq.Environment = explicit
	}
	prepared, err := operation.Prepare(ctx, paths, &frameDispatch, candidateReq)
	if err != nil {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	if prepared.Release != nil {
		defer prepared.Release()
	}
	if prepared.DeferredSource {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	if prepared.Command != "" {
		resolved, ok := d.run.catalogCommand(prepared.Command)
		if !ok {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
		spec = resolved
	}
	mode := prepared.Mode
	if mode == "" {
		mode = selectEffectMode(spec, "")
	} else {
		mode = selectEffectMode(spec, mode)
	}
	for _, target := range prepared.Review.PathTargets {
		if target.Path == "" || target.Write {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
		boundPath, bindErr := paths.Bind(ctx, target.Path, false)
		if bindErr != nil || boundPath.Null {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
	}
	prepared.Review.PathTargets = absolutePathTargets(paths.Cwd().Abs, d.run.tc.Host.SessionScratchDir, prepared.Review.PathTargets)
	if err := frameDispatch.checkPreparedPolicy(ctx, d.run.tc, spec, mode, candidateReq, paths.Cwd(), prepared.Review); err != nil {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	tool := prepared.Tool
	if tool == "" {
		tool = operation.Tool
	}
	var operationDef toolcontract.OperationDefinition
	if tool == "" {
		definitions, defErr := d.run.controlDefinitions()
		if defErr != nil {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
		var ok bool
		operationDef, ok = definitions[spec.Name]
		if !ok {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
	} else if definition, ok := d.run.registry.ProgramStageOperation(tool, spec.Name); ok {
		operationDef = offeredProgramDefinition(tool, definition.Operation, operation.SecretSlots)
	} else if tool == spec.Name {
		operationDef, err = toolcontract.CatalogCommandOperation(spec, d.run.catalog.Language.Limits)
		if err != nil {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
	} else {
		definitions, defErr := d.run.controlDefinitions()
		if defErr != nil {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
		var ok bool
		operationDef, ok = definitions[spec.Name]
		if !ok {
			return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
		}
	}
	bound, err := toolcontract.BindOperation(operationDef, candidateReq.Invocation, spec.Name, mode, frameDispatch.childEffectSet(ctx, spec, mode, candidateReq))
	if err != nil {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if !readOnly.Allows(bound.Effects()) {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	if err := d.run.surface.ValidateOperation(bound); err != nil {
		return toolcontract.BoundOperation{}, commandprogram.ArgvReview{}, false
	}
	review := prepared.Review
	review.OperationID = operationDef.Facts().Identity
	return bound, review, true
}

func nativeReviewPathTargets(ctx context.Context, tc tools.ToolContext, command, cwd string, targets []commandprogram.PathTarget) []commandprogram.PathTarget {
	resolved := absolutePathTargets(cwd, tc.Host.SessionScratchDir, targets)
	if !tools.SupportsNativeControlPlaneRead(command) {
		return resolved
	}
	for i, target := range targets {
		if !target.Write {
			probe := resolved[i].Path
			if strings.HasPrefix(target.Path, "@") {
				probe = target.Path
			}
			if path := tc.ExactControlPlaneReadPath(ctx, probe); path != "" {
				resolved[i].Path = path
			}
		}
	}
	return resolved
}

func absolutePathTargets(cwd, scratch string, targets []commandprogram.PathTarget) []commandprogram.PathTarget {
	if targets == nil {
		return nil
	}
	resolved := make([]commandprogram.PathTarget, len(targets))
	for i, target := range targets {
		resolved[i] = target
		if target.Path == "@scratch" || strings.HasPrefix(target.Path, "@scratch/") {
			rel := strings.TrimPrefix(target.Path, "@scratch")
			rel = strings.TrimPrefix(rel, "/")
			clean := filepath.Clean(rel)
			if scratch != "" && clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				resolved[i].Path = filepath.Join(scratch, clean)
			}
			continue
		}
		if target.Path != "" && !filepath.IsAbs(target.Path) {
			resolved[i].Path = filepath.Clean(filepath.Join(cwd, target.Path))
		}
	}
	return resolved
}
