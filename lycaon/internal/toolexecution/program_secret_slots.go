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
	data := describeOutsideSink(facts, argv, scanned, firstPath)
	return &toolrejection.ToolReject{Code: "SECRET_REFERENCE_OUTSIDE_SINK", Data: data}
}

func describeOutsideSink(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview, scanned map[string]any, firstPath string) map[string]any {
	data := map[string]any{}
	isExternal := facts.Identity == "external" ||
		facts.Contract.Owner == "processes" ||
		(len(facts.Commands) == 1 && facts.Commands[0].Name == "external")
	if isExternal {
		data["secret_refused_external"] = true
	}
	sinkOpts := nativeSecretSinkOptions(facts, argv)
	if len(sinkOpts) > 0 {
		data["secret_sink_options"] = sinkOpts
	}
	realSinkSlots := facts.Contract.SecretReferenceArgs
	if isExternal {
		realSinkSlots = make([]string, 0, len(facts.Contract.SecretReferenceArgs))
		for _, slot := range facts.Contract.SecretReferenceArgs {
			if slot != "command" {
				realSinkSlots = append(realSinkSlots, slot)
			}
		}
	}
	if len(realSinkSlots) > 0 && secretcap.ReferenceUseInSlots(scanned, realSinkSlots).Complete {
		data["secret_other_references_resolve"] = true
	}
	place, field := classifyOutsideSinkPlace(facts, argv, sinkOpts, firstPath)
	if place != "" {
		data["secret_place"] = place
	}
	if field != "" {
		data["field"] = field
	}
	return data
}

func classifyOutsideSinkPlace(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview, sinkOpts []string, firstPath string) (place, field string) {
	if argv != nil {
		// Inspect only non-sink options so a valid sink like -u is never blamed
		// when a later non-sink option like -o carries the offending reference.
		for _, opt := range argv.Options {
			if slices.Contains(sinkOpts, opt.Option) || isCatalogSinkOption(facts, opt.Option) {
				continue
			}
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

func isCatalogSinkRole(role string) bool {
	switch role {
	case "credentials", "header", "body", "part":
		return true
	}
	return false
}

func isCatalogSinkOption(facts toolcontract.OperationFacts, option string) bool {
	for _, cmd := range facts.Commands {
		for _, form := range cmd.Forms {
			if slices.Contains(form.Spellings, option) {
				return isCatalogSinkRole(form.ValueRole)
			}
		}
	}
	return false
}

func nativeSecretSinkOptions(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview) []string {
	var opts []string
	if argv != nil {
		for opt := range argv.ValueSinks {
			opts = append(opts, opt)
		}
		for opt := range argv.PairSinks {
			opts = append(opts, opt)
		}
	}
	if len(facts.Contract.SecretReferenceArgs) > 0 {
		for _, cmd := range facts.Commands {
			for _, form := range cmd.Forms {
				if isCatalogSinkRole(form.ValueRole) && len(form.Spellings) > 0 {
					opts = append(opts, form.Spellings[0])
				}
			}
		}
	}
	slices.Sort(opts)
	return slices.Compact(opts)
}
