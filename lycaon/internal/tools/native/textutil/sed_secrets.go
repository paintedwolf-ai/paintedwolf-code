package textutil

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/textutil/sedscript"
)

// markedSedCompiler refuses a regex with a secret in it: its matches would
// tell about the value.
type markedSedCompiler struct {
	sedCompiler
	marks *commandprogram.SecretMarks
}

func (c markedSedCompiler) Compile(ctx context.Context, pattern string, extended, fold bool) (sedscript.Regex, error) {
	if commandprogram.HoldsSecretMark(pattern) {
		return nil, searchedSecret(c.marks, pattern)
	}
	return c.sedCompiler.Compile(ctx, pattern, extended, fold)
}

func searchedSecret(marks *commandprogram.SecretMarks, pattern string) error {
	return &toolrejection.ToolReject{Code: policycode.SecretValueOpaque, NoFallback: true, Data: map[string]any{"command": "sed", "opaque_operation": "sed /" + marks.Shown(pattern) + "/"}}
}

// checkSedPlaces admits a sed that only puts its secrets whole into its
// output, where the one who takes the output gives them their values.
func checkSedPlaces(request commandprogram.OperationRequest, plan *preparedSed) error {
	outside := func(place, field string) error {
		return &toolrejection.ToolReject{Code: policycode.SecretReferenceOutsideSink, NoFallback: true, Data: map[string]any{"command": "sed", "secret_place": place, "field": field}}
	}
	if plan.program == nil {
		return outside("non_sink_option", "-f")
	}
	for _, file := range plan.source.Files {
		if commandprogram.HoldsSecretMark(file.Value) {
			return outside("path", "path")
		}
	}
	named := 0
	for _, word := range request.Argv {
		named += commandprogram.CountSecretMarks(word.Value)
	}
	placed, searched, ok := plan.program.Places(commandprogram.CountSecretMarks, apartFromSecrets)
	if searched != "" {
		return searchedSecret(request.Marks, searched)
	}
	if !ok || placed != named {
		return outside("replacement", "sed")
	}
	return nil
}

// apartFromSecrets reports a plain text that no part of a mark can be in: it
// begins and ends with characters that no mark has.
func apartFromSecrets(regex string) bool {
	return sedscript.PlainText(regex) && !markByte(regex[0]) && !markByte(regex[len(regex)-1])
}

func markByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("{}:-", c) >= 0
}
