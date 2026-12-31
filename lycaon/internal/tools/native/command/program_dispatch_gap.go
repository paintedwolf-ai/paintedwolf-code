package command

import (
	"errors"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// GapLaunchable reports whether an unsupported form may run as its installed
// program: the catalog allows it for the command, and one is installed.
func (d *ProgramDispatcher) GapLaunchable(request commandprogram.OperationRequest) bool {
	return len(request.Argv) > 0 && d.run.commands[request.Argv[0].Value].Unsupported.Fallback && d.installedLaunchable(request)
}

// installedLaunchable reports whether a native name has an installed program
// that the launch's own lookup finds and policy lets run.
func (d *ProgramDispatcher) installedLaunchable(request commandprogram.OperationRequest) bool {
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
	name := request.Argv[0].Value
	native := d.natives[name]
	// A closed owner or a policy-barred argv refuses wherever it is bound.
	if native.ClosedForms || (native.DisallowGap != nil && native.DisallowGap(request.Argv)) {
		return false
	}
	return (ExternalStages{ToolContext: d.run.tc, Cwd: d.paths.Cwd(), BaseEnvironment: d.run.launch.environment}).Installed(name, request.Environment)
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
