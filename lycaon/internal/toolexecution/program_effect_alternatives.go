package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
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

// enrichNativeEffectRejection attaches mode attribution and a validated
// operation-specific read-only alternative to native child-effect refusals.
func enrichNativeEffectRejection(ctx context.Context, surface ProgramSurface, effect NativeEffect, tc tools.ToolContext, err error) {
	rejected := toolrejection.AsToolReject(err)
	if rejected == nil || (rejected.Code != policycode.CommandEffectNotAllowed && rejected.Code != policycode.CommandOperationNotAllowed) {
		return
	}
	if rejected.Data == nil {
		rejected.Data = map[string]any{}
	}
	if strings.TrimSpace(tc.Identity.ParentSessionID) != "" {
		rejected.Data[commandsurface.RejectWorkerLeg] = true
	}
	if tc.Source.AskMode {
		if _, ok := rejected.Data[commandsurface.RejectSessionMode]; !ok {
			rejected.Data[commandsurface.RejectSessionMode] = string(api.SessionModeAsk)
		}
		chatMode, chatOK := hostctx.RoundMode(ctx, tc.ChatSessionID())
		sessMode, sessOK := hostctx.RoundMode(ctx, tc.Identity.SessionID)
		if (chatOK && chatMode == api.SessionModeAgent) || (sessOK && sessMode == api.SessionModeAgent) {
			rejected.Data[commandsurface.RejectSessionMode] = string(api.SessionModeAgent)
			rejected.Data[commandsurface.RejectModeDenied] = true
		}
	}

	reach := toolreach.FromContext(ctx)
	if !reach.Known() && turnReachKnown(tc) {
		reach = tools.TurnReach(tc)
	}
	if !reach.Known() {
		delete(rejected.Data, "expected_form")
		return
	}
	switch reach.Status(toolreach.ProgramTool) {
	case toolreach.Absent:
		delete(rejected.Data, "expected_form")
		return
	case toolreach.Loadable:
		if reach.Status(toolreach.LoaderTool) != toolreach.Callable {
			delete(rejected.Data, "expected_form")
			return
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
		return
	}
	if cmd, _ := rejected.Data["command"].(string); cmd != "" && !reach.Program(cmd) {
		delete(rejected.Data, "expected_form")
	}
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
		argv = dropOptions(spec, stageArgv, alt.DropOptions)
	case alt.AddOption != "":
		argv = addOption(spec, stageArgv, alt.AddOption)
	case len(alt.Command) > 0:
		argv = replacementCommand(alt, effect)
	}
	if len(argv) == 0 {
		return nil, ""
	}
	return argv, alt.NextAction
}

// dropOptions removes every spelling of the dropped forms before "--",
// with the value an optional-attached form carries, and refuses a result
// that still binds one of them.
func dropOptions(spec toolcontract.CommandSpecification, argv []string, keys []string) []string {
	words := strings.Fields(spec.Name)
	if len(argv) <= len(words) {
		return nil
	}
	var forms []toolcontract.OptionForm
	for _, form := range spec.Forms {
		if slices.Contains(keys, form.Spellings[0]) {
			forms = append(forms, form)
		}
	}
	out := slices.Clone(argv[:1])
	removed := false
	for i := 1; i < len(argv); i++ {
		w := argv[i]
		if w == "--" {
			out = append(out, argv[i:]...)
			break
		}
		form, exact, attached := matchDroppedForm(forms, w)
		if !exact && !attached {
			out = append(out, w)
			continue
		}
		removed = true
		if exact && form.Consumption == "optional-attached-or-empty" && i+1 < len(argv) && argv[i+1] == "" {
			i++
		}
	}
	if !removed {
		return nil
	}
	fields := make(commandprogram.Fields, len(out))
	for i, w := range out {
		fields[i] = commandprogram.Field{Value: w}
	}
	rebound, err := (commandprogram.CatalogBinder{}).Bind(spec, fields)
	if err != nil {
		return nil
	}
	for _, key := range keys {
		if _, still := rebound.Last(key); still {
			return nil
		}
	}
	return out
}

// matchDroppedForm reports a word that is a dropped form's spelling, or that
// spelling with an attached value when the form takes one.
func matchDroppedForm(forms []toolcontract.OptionForm, word string) (toolcontract.OptionForm, bool, bool) {
	for _, form := range forms {
		for _, spelling := range form.Spellings {
			if word == spelling {
				return form, true, false
			}
			if form.Arity == 0 {
				continue
			}
			long := strings.HasPrefix(spelling, "--")
			if (long && strings.HasPrefix(word, spelling+"=")) || (!long && len(spelling) == 2 && strings.HasPrefix(word, spelling)) {
				return form, false, true
			}
		}
	}
	return toolcontract.OptionForm{}, false, false
}

// addOption appends the option to a one-word command and places it after the
// subcommand of a subcommand form, past the global options before it.
func addOption(spec toolcontract.CommandSpecification, argv []string, option string) []string {
	words := strings.Fields(spec.Name)
	if len(argv) <= len(words) || slices.Contains(argv, option) {
		return nil
	}
	if len(words) == 1 {
		return append(slices.Clone(argv), option)
	}
	idx := 1 + spec.GlobalOptionWords(argv[1:]) + len(words) - 1
	if idx > len(argv) {
		idx = len(argv)
	}
	return slices.Concat(argv[:idx], []string{option}, argv[idx:])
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
