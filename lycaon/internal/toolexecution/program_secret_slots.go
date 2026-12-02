package toolexecution

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Native reference sinks are explicit immutable operation metadata. The retained
// structured interface's nil-slot whole-argument convention does not make an
// executable name, embedded program or computed destination a disclosure sink.
func validateNativeSecretSlots(contract toolcontract.Contract, args map[string]any) error {
	return validateNativeSecretSlotsDetailed(toolcontract.OperationFacts{Contract: contract}, nil, args)
}

func validateNativeSecretSlotsDetailed(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview, args map[string]any) error {
	if !facts.Contract.AcceptsSecretReferences() {
		return nil
	}
	if literal, ok := args["resolve_secret_references"].(bool); ok && !literal {
		return nil
	}
	scanned := argsWithoutSecretUse(args)
	firstPath, outside := secretcap.FirstReferencePathOutsideSlots(scanned, facts.Contract.SecretReferenceArgs)
	if !outside.Complete && !outside.Malformed {
		return nil
	}
	data := describeOutsideSink(facts, argv, firstPath)
	return &toolrejection.ToolReject{Code: "SECRET_REFERENCE_OUTSIDE_SINK", Data: data}
}

func describeOutsideSink(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview, firstPath string) map[string]any {
	data := map[string]any{}
	if facts.Identity == "external" {
		data["secret_refused_external"] = true
	}
	if sinkOpts := nativeSecretSinkOptions(facts, argv); len(sinkOpts) > 0 {
		data["secret_sink_options"] = sinkOpts
	}
	place, field := classifyOutsideSinkPlace(facts, argv, firstPath)
	if place != "" {
		data["secret_place"] = place
	}
	if field != "" {
		data["field"] = field
	}
	return data
}

func classifyOutsideSinkPlace(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview, firstPath string) (place, field string) {
	if argv != nil {
		for _, opt := range argv.Options {
			for _, val := range opt.Values {
				if secretmatch.ContainsReferenceToken(val) || secretmatch.ContainsMalformedReferenceToken(val) {
					if isPathOption(facts, opt.Option) {
						return "path", opt.Option
					}
					return "non_sink_option", opt.Option
				}
			}
		}
		for _, target := range argv.PathTargets {
			if secretmatch.ContainsReferenceToken(target.Path) || secretmatch.ContainsMalformedReferenceToken(target.Path) {
				return "path", "path"
			}
		}
	}
	cleanPath := strings.TrimPrefix(firstPath, "/")
	if cleanPath != "" {
		lower := strings.ToLower(cleanPath)
		if strings.Contains(lower, "path") || strings.Contains(lower, "file") || lower == "output" {
			return "path", cleanPath
		}
	}
	if facts.Identity == "external" {
		if cleanPath == "" {
			cleanPath = "command"
		}
		return "non_sink_option", cleanPath
	}
	if len(facts.Contract.SecretReferenceArgs) == 0 {
		name := facts.Identity
		if argv != nil && argv.Command != "" {
			name = argv.Command
		}
		if name == "" {
			name = cleanPath
		}
		return "builtin_argument", name
	}
	if cleanPath == "" {
		cleanPath = facts.Identity
	}
	return "non_sink_option", cleanPath
}

func isPathOption(facts toolcontract.OperationFacts, option string) bool {
	if option == "-o" || option == "--output" || option == "--path" {
		return true
	}
	for _, cmd := range facts.Commands {
		for _, form := range cmd.Forms {
			if slices.Contains(form.Spellings, option) {
				return form.ValueRole == "path"
			}
		}
	}
	return false
}

func nativeSecretSinkOptions(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview) []string {
	if facts.Identity == "http_request" || (argv != nil && argv.Command == "curl") {
		return []string{"-u", "-H", "-d", "--data-raw", "--data-binary", "-F", "--json", "--pass"}
	}
	if argv == nil {
		return nil
	}
	var opts []string
	for opt := range argv.ValueSinks {
		opts = append(opts, opt)
	}
	for opt := range argv.PairSinks {
		opts = append(opts, opt)
	}
	slices.Sort(opts)
	return slices.Compact(opts)
}
