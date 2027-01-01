package command

import (
	"context"
	"regexp"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// opaqueSecret refuses an operation that would answer from a secret's stand-in.
func opaqueSecret(operation string) *toolrejection.ToolReject {
	return toolrejection.RejectInvalidArguments(policycode.SecretValueOpaque, map[string]any{"opaque_operation": operation})
}

func foundSecretReference(field string) *toolrejection.ToolReject {
	return toolrejection.RejectInvalidArguments(policycode.SecretReferenceOutsideSink, map[string]any{"field": field, "secret_place": "found_text"})
}

// publicRequest takes the program's marks out of a reached command. Every
// command, launch and evaluator operation passes it before its owner sees a
// word; only commands that pass text on receive the marks again.
func publicRequest(request commandprogram.OperationRequest) (commandprogram.OperationRequest, *toolrejection.ToolReject) {
	request = request.Public()
	if len(request.Argv) == 0 {
		return request, nil
	}
	name := request.Argv[0].Value
	if !commandprogram.CarriesSecretInput(name) {
		request.Marks.GuardFiles(request.Argv, opaqueSecret(name))
	}
	if !commandprogram.CarriesSecretArguments(name) && request.Marks != nil && namesReference(request.WithMarks().Argv.Values()) {
		return request, foundSecretReference(name)
	}
	if name == "printf" && request.Marked != nil {
		if conversion := measuringConversion(request.Marked.Argv[1:]); conversion != "" {
			return request, opaqueSecret("printf " + conversion)
		}
	}
	return request, nil
}

// foundLaunchReference reports a reference that the command only read, in an
// argument or in an exported variable of a launch. It never becomes a value, so
// it cannot stand beside a secret that the command names.
func foundLaunchReference(request commandprogram.OperationRequest) bool {
	if request.Marks == nil {
		return false
	}
	words := request.WithMarks()
	return namesReference(words.Argv.Values()) || namesReference(words.Environment)
}

func namesReference(texts []string) bool {
	for _, text := range texts {
		if secretmatch.ContainsReferenceToken(text) {
			return true
		}
	}
	return false
}

// computesOnSecret reports a native command with a secret among its own words
// that would use the secret's reference as if it were the value.
func computesOnSecret(spec toolcontract.CommandSpecification, contract toolcontract.Contract, prepared NativePrepared, request commandprogram.OperationRequest) bool {
	if request.Marked == nil || prepared.ManagedWrite != nil || prepared.PlacesSecrets || contract.AcceptsSecretReferences() || commandprogram.CarriesSecretArguments(spec.Name) {
		return false
	}
	nested := false
	for _, field := range request.Marked.Argv {
		if spec.Name == "find" {
			switch field.Value {
			case "-exec", "-execdir":
				nested = true
			case ";", "+":
				nested = false
			}
		}
		if !nested && commandprogram.HoldsSecretMark(field.Value) {
			return true
		}
	}
	return false
}

// guardInput keeps a command that computes on its input from computing on a mark.
func guardInput(request commandprogram.OperationRequest, streams commandprogram.Streams) commandprogram.Streams {
	if len(request.Argv) == 0 || commandprogram.CarriesSecretInput(request.Argv[0].Value) {
		return streams
	}
	return request.Marks.GuardInput(streams, opaqueSecret(request.Argv[0].Value))
}

var printfConversion = regexp.MustCompile(`%[-+ #0]*(\*|[0-9]*)(\.(?:\*|[0-9]*))?([a-zA-Z%])`)

// measuringConversion is the printf conversion that would print a secret by
// its length or characters. Only a %s or %b without a precision prints it whole.
func measuringConversion(words commandprogram.Fields) string {
	if len(words) > 1 && words[0].Value == "--" {
		words = words[1:]
	}
	if len(words) < 2 {
		return ""
	}
	// By operand of one pass, the conversion that takes it, and "" for one that prints it whole.
	var takes []string
	for _, c := range printfConversion.FindAllStringSubmatch(words[0].Value, -1) {
		whole, width, precision, verb := c[0], c[1], c[2], c[3]
		if verb == "%" {
			continue
		}
		if width == "*" {
			takes = append(takes, whole)
		}
		if precision == ".*" {
			takes = append(takes, whole)
		}
		if (verb == "s" || verb == "b") && precision == "" {
			whole = ""
		}
		takes = append(takes, whole)
	}
	for i, operand := range words[1:] {
		if len(takes) > 0 && takes[i%len(takes)] != "" && commandprogram.HoldsSecretMark(operand.Value) {
			return takes[i%len(takes)]
		}
	}
	return ""
}

// launchWithInput starts a program whose input may hold marks. At the first one
// the program waits for the approval; without it the program is ended, so that
// it never takes the part it has read for the whole.
func launchWithInput(ctx context.Context, request commandprogram.OperationRequest, admitted tools.ToolContext, streams commandprogram.Streams, stages ExternalStages) (toolcontract.ProducerResult, error) {
	if request.Marks == nil {
		return stages.Launch(ctx, request, streams)
	}
	running, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	deliver := func(text string) (string, error) {
		if admitted.Effects.ResolveInputSecrets == nil {
			return "", opaqueSecret(request.Argv[0].Value)
		}
		return admitted.Effects.ResolveInputSecrets(ctx, admitted, text)
	}
	streams = request.Marks.DeliverInput(streams, deliver, stop)
	request.Marks.DeliverFiles(request.Argv, deliver, stop)
	result, err := stages.Launch(running, request, streams)
	reject := toolrejection.AsToolReject(context.Cause(running))
	if reject == nil || ctx.Err() != nil {
		return result, err
	}
	refused := refusedResult(reject.Code)
	refused.EffectCertainty = toolcontract.EffectUnknown
	return refused, reject
}

// publicJob gives a background job output streams without marks.
func publicJob(marks *commandprogram.SecretMarks, run func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error)) func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error) {
	return func(ctx context.Context, handle string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		output, errorStream := marks.PublicWriter(nonNilWriter(streams.Output)), marks.PublicWriter(nonNilWriter(streams.Error))
		defer func() { _, _ = output.Close(), errorStream.Close() }()
		streams.Output, streams.Error = output, errorStream
		return run(ctx, handle, streams)
	}
}
