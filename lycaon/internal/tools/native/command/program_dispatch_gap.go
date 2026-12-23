package command

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// GapLaunchable reports whether a native name may run as its installed
// program: a request that names one, found by the launch's own lookup.
func (d *ProgramDispatcher) GapLaunchable(request commandprogram.OperationRequest) bool {
	if len(request.Argv) == 0 || toolcontract.IsExternalLaunchForm(request.Argv[0].Value) {
		return false
	}
	// Installed programs never receive managed secret references through a
	// native-gap fallback.
	for _, word := range request.Argv {
		if secretmatch.ContainsReferenceToken(word.Value) || secretmatch.ContainsMalformedReferenceToken(word.Value) {
			return false
		}
	}
	native := d.natives[request.Argv[0].Value]
	// A closed owner or a policy-barred argv refuses wherever it is bound.
	if native.ClosedForms || (native.DisallowGap != nil && native.DisallowGap(request.Argv)) {
		return false
	}
	return (ExternalStages{ToolContext: d.run.tc, Cwd: d.paths.Cwd(), BaseEnvironment: d.run.baseEnv}).Installed(request.Argv[0].Value, request.Environment)
}

// bindExternal binds the installed program a request starts. In place of a
// native form it keeps the write that form declares, so the stage answers to
// the same rules. A form whose mode no owner can select from its argv counts as
// every mode it declares.
func (d *ProgramDispatcher) bindExternal(ctx context.Context, definition toolcontract.OperationDefinition, spec toolcontract.CommandSpecification, request commandprogram.OperationRequest) (toolcontract.BoundOperation, error) {
	mode := spec.Effects[0].Mode
	effects := d.childEffectSet(ctx, spec, mode, request)
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if request.Gap == nil || !d.commandEffects(ctx, request.Argv.Values(), 0).Allows(mutation) {
		return toolcontract.BindOperation(definition, request.Invocation, spec.Name, mode, effects)
	}
	if effects != nil {
		mutation |= *effects
	}
	bound, err := toolcontract.BindOperation(definition, request.Invocation, spec.Name, mode, &mutation)
	return bound.InPlaceOfWriter(), err
}

// unsupportedForm is the native gap a typed unsupported-form refusal names;
// other refusals (operand errors, policy) are not gaps and never fall back.
func unsupportedForm(spec toolcontract.CommandSpecification, cause error) *toolcontract.NativeGap {
	code, form := "", ""
	var argv *commandprogram.ArgvError
	if errors.As(cause, &argv) {
		code, form = argv.Code.String(), argv.Word
	} else if reject := toolrejection.AsToolReject(cause); reject != nil {
		if reject.NoFallback {
			return nil
		}
		code = reject.Code.String()
		form, _ = reject.Data["word"].(string)
	}
	if code != policycode.CommandOptionUnsupported.String() && code != policycode.CommandNativeFormUnsupported.String() {
		return nil
	}
	return &toolcontract.NativeGap{Command: spec.Name, Code: code, Form: form}
}
