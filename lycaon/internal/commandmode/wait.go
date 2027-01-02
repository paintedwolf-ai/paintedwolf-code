package commandmode

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandprogram/programtext"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// The effect modes of wait.
const (
	WaitForJobs      = "jobs"
	WaitForCondition = "host-condition"
	WaitPreview      = "preview"
)

// waitMode is what a wait waits for. An operand that only the run supplies is
// taken for a job, as in wait $!.
func waitMode(bound commandprogram.BoundArgv) string {
	if _, preview := bound.Last("--preview"); preview {
		return WaitPreview
	}
	if slices.ContainsFunc([]string{"--new", "--change", "--on", "--key", "--since", "--param", "--attach"}, func(option string) bool {
		_, given := bound.Last(option)
		return given
	}) || slices.ContainsFunc(bound.Operands().Values(), func(operand string) bool {
		return !IsJobReference(operand) && strings.Trim(operand, programtext.UnknownValue) != ""
	}) {
		return WaitForCondition
	}
	return WaitForJobs
}

// IsJobReference reports whether an operand names a job: by its handle, its
// number, its process or as %job.
func IsJobReference(operand string) bool {
	switch operand {
	case "":
		return false
	case "%", "%%", "%+", "%-":
		return true
	}
	return isASCIIDigits(strings.TrimPrefix(operand, "%")) || uuid.Validate(operand) == nil
}

// ParksOnHostCondition reports whether a statement of a program waits for
// something of the host, as opposed to time or a job. What only the run decides
// is not counted.
func ParksOnHostCondition(ctx context.Context, program string) bool {
	return anyCommand(ctx, program, func(spec toolcontract.CommandSpecification, fields commandprogram.Fields) bool {
		bound, ok := resolveSpec(ctx, spec, fields)
		effect, declared := spec.Effect(bound.Mode)
		return ok && declared && slices.Contains(effect.Requires, string(toolcontract.TokenAwaitHostCondition))
	})
}

// MayParkOnHostCondition counts also a wait that names something only the run
// supplies.
func MayParkOnHostCondition(ctx context.Context, program string) bool {
	return ParksOnHostCondition(ctx, program) || anyCommand(ctx, program, func(spec toolcontract.CommandSpecification, fields commandprogram.Fields) bool {
		return spec.ModeSelector == toolcontract.ModeSelectorWait &&
			slices.ContainsFunc(fields.Values(), func(word string) bool { return strings.Contains(word, programtext.UnknownValue) })
	})
}

// anyCommand reports whether a command of a program, or one that such a command
// runs, holds.
func anyCommand(ctx context.Context, program string, holds func(toolcontract.CommandSpecification, commandprogram.Fields) bool) bool {
	commands, err := programtext.WrittenCommands(ctx, program)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(commands, func(words []string) bool { return commandHolds(words, holds, 0) })
}

func commandHolds(words []string, holds func(toolcontract.CommandSpecification, commandprogram.Fields) bool, depth int) bool {
	fields := make(commandprogram.Fields, len(words))
	for i, word := range words {
		fields[i] = commandprogram.Field{Value: word}
	}
	spec, ok, err := commandprogram.ResolveCommand(fields)
	if err != nil || !ok || depth > maxScannedChildDepth {
		return false
	}
	if holds(spec, fields) {
		return true
	}
	children, _ := ChildArgvs(commandprogram.CatalogBinder{}, spec, fields)
	return slices.ContainsFunc(children, func(child []string) bool {
		return len(child) > 0 && commandHolds(child, holds, depth+1)
	})
}
