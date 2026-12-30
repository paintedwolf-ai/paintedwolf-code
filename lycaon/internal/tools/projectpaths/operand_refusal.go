package projectpaths

import (
	"errors"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// RefuseOperand refuses a word of a command and says what the command expected
// in its place. Every refusal of an operand is made in this file or by a
// PathError, so that each has a declared reason.
func RefuseOperand(command, form, word, expected string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Data: map[string]any{
		"command": command, "expected_form": form, "word": word, "expected": expected, "reason": expected,
		"operand_reason": string(OperandExpected),
	}}
}

// RefuseOperandEarly is RefuseOperand for a command that did nothing yet.
func RefuseOperandEarly(command, form, word, expected string) *toolrejection.ToolReject {
	refused := RefuseOperand(command, form, word, expected)
	refused.ArgumentValidation, refused.BeforeEffect = true, true
	return refused
}

// RefuseArguments refuses arguments that do not fit the command's form. The
// command did nothing yet.
func RefuseArguments(command, form string) *toolrejection.ToolReject {
	return toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
		"command": command, "expected_form": form, "operand_reason": string(OperandArguments),
	})
}

// RefuseArgv gives a binder error the code and facts of its catalog refusal.
// Any other error stays as it is.
func RefuseArgv(err error, spec toolcontract.CommandSpecification) error {
	var argvErr *commandprogram.ArgvError
	if !errors.As(err, &argvErr) {
		return err
	}
	return errors.Join(err, &toolrejection.ToolReject{Code: argvErr.Code, Data: ArgvFacts(argvErr, spec)})
}

// ArgvFacts are the facts a binder error gives its policy.
func ArgvFacts(refused *commandprogram.ArgvError, spec toolcontract.CommandSpecification) map[string]any {
	facts := map[string]any{
		"command": spec.Name, "word": refused.Word, "expected": refused.Expected, "expected_form": spec.Argv,
		"source_start_byte": refused.Span.StartByte, "source_end_byte": refused.Span.EndByte, "source_line": refused.Span.Line, "source_column": refused.Span.Column,
	}
	if refused.Code == policycode.CommandOperandInvalid {
		facts["operand_reason"] = string(OperandArguments)
	}
	return facts
}
