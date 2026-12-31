package command

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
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
	if native := d.natives[name]; native.DisallowGap != nil && native.DisallowGap(request.Argv) {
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

// nameLaunchRefusal states what a refused launch was: the command as written
// and, for a form the host does not run itself, the forms it does.
func (d *ProgramDispatcher) nameLaunchRefusal(ctx context.Context, request commandprogram.OperationRequest, cause error) error {
	reject, amended := toolrejection.Amend(cause)
	if reject == nil || reject.Code != policycode.CommandEffectNotAllowed && reject.Code != policycode.CommandOperationNotAllowed {
		return cause
	}
	reject.Data["command"] = request.Argv[0].Value
	if request.Gap != nil {
		reject.Data["mode"] = request.Gap.Form
		d.offerNativeForms(ctx, request.Gap, reject)
	}
	return amended
}

// offerNativeForms adds the forms of the gap's command that this program may
// use: the command's own, or its subcommands when the subcommand is the gap.
func (d *ProgramDispatcher) offerNativeForms(ctx context.Context, gap *toolcontract.NativeGap, reject *toolrejection.ToolReject) {
	spec, ok := d.run.catalogCommand(gap.Command)
	table, err := d.run.surface.ProgramTable(ctx)
	if !ok || err != nil {
		return
	}
	commands := []toolcontract.CommandSpecification{spec}
	if spec.Child != nil && spec.Child.Source == toolcontract.ChildFromSubcommand {
		commands = nil
		for _, command := range d.run.catalog.Commands {
			if strings.HasPrefix(command.Name, spec.Name+" ") {
				command.Argv = command.Name
				commands = append(commands, command)
			}
		}
	}
	forms := toolexecution.AdmittedForms(commands, func(command toolcontract.CommandSpecification, effect toolcontract.EffectRequirement) bool {
		effects, err := effect.CommandEffects(nil)
		return err == nil && d.run.surface.AllowsEffects(effects) && table.Mode(command.Name, effect.Mode)
	})
	if len(forms) > 0 {
		reject.Data["expected_form"] = strings.Join(forms, ", ")
	}
}
