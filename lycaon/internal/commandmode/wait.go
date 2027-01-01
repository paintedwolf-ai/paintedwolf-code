package commandmode

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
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
		return !IsJobReference(operand) && strings.Trim(operand, commandprogram.UnknownValue) != ""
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
	commands, err := commandprogram.WrittenCommands(ctx, program)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(commands, func(words []string) bool {
		return requiresToken(ctx, words, toolcontract.TokenAwaitHostCondition, 0)
	})
}

// requiresToken reports whether a command, or the command that it runs, needs
// the token.
func requiresToken(ctx context.Context, words []string, token toolcontract.CommandToken, depth int) bool {
	fields := make(commandprogram.Fields, len(words))
	for i, word := range words {
		fields[i] = commandprogram.Field{Value: word}
	}
	spec, ok, err := commandprogram.ResolveCommand(fields)
	if err != nil || !ok || depth > maxScannedChildDepth {
		return false
	}
	if bound, ok := resolveSpec(ctx, spec, fields); ok {
		if effect, ok := spec.Effect(bound.Mode); ok && slices.Contains(effect.Requires, string(token)) {
			return true
		}
	}
	child, dispatches := ChildArgv(commandprogram.CatalogBinder{}, spec, fields)
	return dispatches && len(child) > 0 && requiresToken(ctx, child, token, depth+1)
}
