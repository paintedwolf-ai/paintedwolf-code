package textutil

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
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

func sedSecretOutside(place, field string) error {
	return &toolrejection.ToolReject{Code: policycode.SecretReferenceOutsideSink, NoFallback: true, Data: map[string]any{"command": "sed", "secret_place": place, "field": field}}
}

// statedRequest is a command as its program states it, before it runs.
func statedRequest(argv commandprogram.Fields) commandprogram.OperationRequest {
	request := commandprogram.OperationRequest{OperationID: argv[0].Value, Argv: argv, Marks: commandprogram.NewSecretMarks()}
	for _, word := range argv {
		request.StatedSecrets = append(request.StatedSecrets, secretmatch.ReferenceIDs(word.Value)...)
	}
	return request.Public()
}

// WritesReference reports a sed that stores a secret it names in its file.
func (o *Owners) WritesReference(ctx context.Context, memory *toolcontract.ProgramMemory, argv commandprogram.Fields) bool {
	if len(argv) == 0 || argv[0].Value != "sed" {
		return false
	}
	owners := *o
	owners.Revisions.Memory = memory
	prepared, err := owners.Prepare(ctx, statedRequest(argv))
	if err != nil {
		return false
	}
	defer prepared.Close()
	return prepared.ManagedWrite != nil || prepared.SecretWriteTools() != nil
}

// checkSedPlaces admits a sed that only puts its secrets whole into its
// output, where the one who takes the output gives them their values.
func checkSedPlaces(request commandprogram.OperationRequest, plan *preparedSed) error {
	if plan.program == nil {
		return sedSecretOutside("non_sink_option", "-f")
	}
	for _, file := range plan.source.Files {
		if commandprogram.HoldsSecretMark(file.Value) {
			return sedSecretOutside("path", "path")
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
		return sedSecretOutside("replacement", "sed")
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
