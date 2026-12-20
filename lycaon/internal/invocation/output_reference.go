package invocation

import (
	"strings"
	"unicode"
)

// Output references name rows of invocation_program_outputs. Every producer
// builds them here, so the grammar below is the only one consumers check:
// "output:" followed by one or more non-empty, space-free segments joined by ":".
const outputReferencePrefix = "output:"

func outputReference(segments ...string) string {
	return outputReferencePrefix + strings.Join(segments, ":")
}

// ProgramOutputReference names a program's retained stream.
func ProgramOutputReference(program, stream string) string {
	return outputReference("program", program, stream)
}

// ProgramSourceReference names a program's submitted source.
func ProgramSourceReference(program string) string {
	return outputReference("program-source", program)
}

// ProgressReference names an execution's progress detail.
func ProgressReference(execution string) string {
	return outputReference("progress", execution)
}

// ExecutionOutputReference names one child execution's retained stream.
func ExecutionOutputReference(execution, stream string) string {
	return outputReference(execution, stream)
}

func deliveryWindowReference(program, stream string) string {
	return outputReference("program", program, "window", stream)
}

func executionTransportReference(execution string) string {
	return outputReference(execution, "transport")
}

func operationInputReference(id string) string {
	return outputReference("operation-input", id)
}

// IsOutputReference reports whether ref follows the output reference grammar.
func IsOutputReference(ref string) bool {
	rest, ok := strings.CutPrefix(ref, outputReferencePrefix)
	if !ok || rest == "" {
		return false
	}
	for _, segment := range strings.Split(rest, ":") {
		if segment == "" || strings.ContainsFunc(segment, unicode.IsSpace) {
			return false
		}
	}
	return true
}
