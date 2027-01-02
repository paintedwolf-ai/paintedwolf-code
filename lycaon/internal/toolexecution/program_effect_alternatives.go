package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var compiledAlternativeSpecs = sync.OnceValues(func() (map[string]toolcontract.CommandSpecification, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	index := make(map[string]toolcontract.CommandSpecification, len(catalog.Commands))
	for _, spec := range catalog.Commands {
		index[spec.Name] = spec
	}
	return index, nil
})

// enrichNativeEffectRejection adds mode attribution and a validated
// operation-specific read-only alternative to native child-effect refusals.
func enrichNativeEffectRejection(ctx context.Context, surface ProgramSurface, effect NativeEffect, tc tools.ToolContext, err error) error {
	rejected, amended := toolrejection.Amend(err)
	if rejected == nil || (rejected.Code != policycode.CommandEffectNotAllowed && rejected.Code != policycode.CommandOperationNotAllowed) {
		return err
	}
	if strings.TrimSpace(tc.Identity.ParentSessionID) != "" {
		rejected.Data[commandsurface.RejectWorkerLeg] = true
	}
	if tc.Source.AskMode {
		if cause, err := tools.AskModeRefusalCause(ctx, tc, nil); err == nil {
			upgradeAskRefusalCause(rejected.Data, cause)
		}
	}

	reach := toolreach.FromContext(ctx)
	if !reach.Known() && turnReachKnown(tc) {
		reach = tools.TurnReach(tc)
	}
	if !reach.Known() {
		delete(rejected.Data, "expected_form")
		return amended
	}
	switch reach.Status(toolreach.ProgramTool) {
	case toolreach.Absent:
		delete(rejected.Data, "expected_form")
		return amended
	case toolreach.Loadable:
		if reach.Status(toolreach.LoaderTool) != toolreach.Callable {
			delete(rejected.Data, "expected_form")
			return amended
		}
		rejected.Data["tool_loadable"] = true
		rejected.Data["can_request_tools"] = true
	case toolreach.Callable:
		rejected.Data["can_command"] = true
	}

	codeInstead, nextAction := buildValidatedReadOnlyAlternative(ctx, surface, effect, tc, reach)
	if codeInstead != "" && nextAction != "" {
		rejected.Data["code_instead"] = codeInstead
		rejected.Data["next_action"] = nextAction
		return amended
	}
	if cmd, _ := rejected.Data["command"].(string); cmd != "" && !reach.Program(cmd) {
		delete(rejected.Data, "expected_form")
	}
	return amended
}

func buildValidatedReadOnlyAlternative(ctx context.Context, surface ProgramSurface, effect NativeEffect, tc tools.ToolContext, reach toolreach.Request) (string, string) {
	bound := effect.Operation
	if bound.Publication() != toolcontract.NoPublication || effect.ValidateCandidate == nil {
		return "", ""
	}
	for _, word := range effect.Stage.Argv {
		if secretmatch.ContainsReferenceToken(word) || secretmatch.ContainsMalformedReferenceToken(word) {
			return "", ""
		}
	}
	candidateArgv, nextAction := candidateReadOnlyForm(bound, effect)
	if len(candidateArgv) == 0 || nextAction == "" {
		return "", ""
	}
	for _, word := range candidateArgv {
		if word == "" || strings.ContainsAny(word, "\n\r\x00") || secretmatch.ContainsReferenceToken(word) || secretmatch.ContainsMalformedReferenceToken(word) {
			return "", ""
		}
	}
	candidateBound, candidateReview, freshArgv, ok := effect.ValidateCandidate(ctx, candidateArgv)
	if !ok || len(freshArgv) == 0 {
		return "", ""
	}
	for _, word := range freshArgv {
		if word == "" || strings.ContainsAny(word, "\n\r\x00") || secretmatch.ContainsReferenceToken(word) || secretmatch.ContainsMalformedReferenceToken(word) {
			return "", ""
		}
	}
	candidateCmd := candidateBound.Command()
	if candidateCmd == "" || !reach.Program(candidateCmd) {
		return "", ""
	}
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if !readOnly.Allows(candidateBound.Effects()) {
		return "", ""
	}
	if surface.ValidateOperation(candidateBound) != nil {
		return "", ""
	}
	if !candidateTargetsReadable(ctx, candidateBound.Invocation(), candidateReview, tc) {
		return "", ""
	}
	return toolreach.QuoteProgramPaths(freshArgv, pathOperandIndices(freshArgv, candidateReview), projectpaths.FolderVariables(tc)), nextAction
}

func pathOperandIndices(argv []string, review commandprogram.ArgvReview) []int {
	if len(review.PathTargets) == 0 || len(argv) < 2 {
		return nil
	}
	targets := make(map[string]struct{}, len(review.PathTargets))
	for _, target := range review.PathTargets {
		if target.Path != "" {
			targets[filepath.Clean(target.Path)] = struct{}{}
		}
	}
	var indices []int
	for i := 1; i < len(argv); i++ {
		if argv[i] == "" {
			continue
		}
		if _, ok := targets[filepath.Clean(argv[i])]; ok {
			indices = append(indices, i)
		}
	}
	return indices
}

func candidateTargetsReadable(ctx context.Context, inv toolcontract.OperationInvocation, review commandprogram.ArgvReview, tc tools.ToolContext) bool {
	if tc.CheckScopePolicy(ctx, inv.Scope.RootID, inv.Scope.Directory, false) != nil {
		return false
	}
	if len(review.PathTargets) == 0 {
		return false
	}
	for _, target := range review.PathTargets {
		if target.Path == "" || target.Write || !filepath.IsAbs(target.Path) {
			return false
		}
		if tc.CheckScopePolicy(ctx, inv.Scope.RootID, target.Path, false) != nil {
			return false
		}
		if len(tc.Source.Roots) > 0 && !pathWithinAllowedReadRoots(target.Path, tc) {
			return false
		}
	}
	return true
}

func pathWithinAllowedReadRoots(path string, tc tools.ToolContext) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for _, root := range tc.Source.Roots {
		if root.Path != "" && withinDir(root.Path, path) {
			return true
		}
	}
	for _, allowed := range []string{tc.Host.SessionScratchDir, tc.Host.SessionOutputDir, tc.Host.HostDataDir, tc.Source.WorkerBranchRoot} {
		if allowed != "" && withinDir(allowed, path) {
			return true
		}
	}
	for _, root := range tc.Files.ReadRoots {
		if root != "" && withinDir(root, path) {
			return true
		}
	}
	return false
}

func withinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// candidateReadOnlyForm builds the read-only form the bound mode's catalog
// alternative declares: the stage argv with options dropped or one added, or
// a replacement command over the bound operands or the single target path.
func candidateReadOnlyForm(bound toolcontract.BoundOperation, effect NativeEffect) (argv []string, nextAction string) {
	specs, err := compiledAlternativeSpecs()
	if err != nil {
		return nil, ""
	}
	spec, ok := specs[bound.Command()]
	if !ok {
		return nil, ""
	}
	requirement, ok := spec.Effect(bound.Mode())
	if !ok || requirement.Alternative == nil {
		return nil, ""
	}
	alt := requirement.Alternative
	if alt.RequiresPathTargets && (effect.Argv == nil || len(effect.Argv.PathTargets) == 0) {
		return nil, ""
	}
	stageArgv := effect.Stage.Argv
	switch {
	case len(alt.DropOptions) > 0:
		argv, ok = commandprogram.DropOptions(spec, stageArgv, alt.DropOptions)
	case alt.AddOption != "":
		argv, ok = commandprogram.AddOption(spec, stageArgv, alt.AddOption)
	case len(alt.Command) > 0:
		argv = replacementCommand(alt, effect)
	}
	if !ok || len(argv) == 0 {
		return nil, ""
	}
	return argv, alt.NextAction
}

// replacementCommand runs the declared command over the bound operands or the
// single target path, ending options before any dash-led operand.
func replacementCommand(alt *toolcontract.EffectAlternative, effect NativeEffect) []string {
	var operands []string
	switch alt.Operands {
	case toolcontract.AlternativeOperandsBound:
		if effect.Argv != nil {
			operands = effect.Argv.Operands
		}
	case toolcontract.AlternativeOperandsTargetPath:
		if path := extractSingleTargetPath(effect); path != "" {
			operands = []string{path}
		}
	}
	if len(operands) == 0 {
		return nil
	}
	args := slices.Clone(alt.Command)
	if slices.ContainsFunc(operands, func(op string) bool { return strings.HasPrefix(op, "-") }) {
		args = append(args, "--")
	}
	return append(args, operands...)
}

func extractSingleTargetPath(effect NativeEffect) string {
	if effect.Argv != nil {
		for _, opt := range effect.Argv.Options {
			if opt.Option == "--path" && len(opt.Values) == 1 && opt.Values[0] != "" {
				return opt.Values[0]
			}
		}
	}
	if path, ok := effect.Arguments["path"].(string); ok && path != "" {
		return path
	}
	return ""
}

func upgradeAskRefusalCause(data map[string]any, cause toolrejection.RefusalCause) {
	if data == nil {
		return
	}
	if cur, _ := data[commandsurface.RejectRefusalCause].(string); cur == string(toolrejection.RefusalCauseAskMode) {
		data[commandsurface.RejectRefusalCause] = string(cause)
	}
	if mixed, _ := data["refusal_cause_mixed"].(bool); mixed {
		for _, key := range []string{"denied_mutation_cause", "denied_external_exec_cause", "denied_network_egress_cause"} {
			if cur, _ := data[key].(string); cur == string(toolrejection.RefusalCauseAskMode) {
				data[key] = string(cause)
			}
		}
	}
}
