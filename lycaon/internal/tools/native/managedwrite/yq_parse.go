package managedwrite

import (
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
)

// ParseYqRequest checks a yq -i invocation that names a secret, in an --arg
// value or in a text of its expression, and compiles it into a DocumentEdit.
// Neither gojq nor yqlib ever receives secret bytes.
func ParseYqRequest(bound commandprogram.BoundArgv, rawArgv commandprogram.Fields) (*Request, error) {
	_, malformed := InspectArgvSecrets(rawArgv)
	if malformed {
		return nil, MalformedReference("yq")
	}

	var (
		inPlace        bool
		exprFlag       string
		hasExprFlag    bool
		explicitInput  string
		explicitOutput string
		edit           = &DocumentEdit{mark: newMark()}
		secrets        []SecretVariable
		seenArgs       = map[string]bool{}
	)

	for _, item := range bound.Items {
		opt := item.Option
		if opt == nil {
			continue
		}
		switch opt.Key {
		case "-i":
			inPlace = true
		case "-M":
			// Harmless no-color flag.
		case "--expression":
			if hasExprFlag || len(opt.Values) != 1 {
				return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
			}
			exprFlag = opt.Values[0].Value
			hasExprFlag = true
		case "-p":
			if len(opt.Values) != 1 {
				return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
			}
			val := strings.TrimPrefix(opt.Values[0].Value, "=")
			if secretmatch.ContainsReferenceToken(val) || !isAllowedYqSinkFormat(val) {
				return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
			}
			explicitInput = normalizeYqSinkFormat(val)
		case "-o":
			if len(opt.Values) != 1 {
				return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
			}
			val := strings.TrimPrefix(opt.Values[0].Value, "=")
			if secretmatch.ContainsReferenceToken(val) || !isAllowedYqSinkFormat(val) {
				return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
			}
			explicitOutput = normalizeYqSinkFormat(val)
		case "--arg":
			if len(opt.Values) != 2 {
				return nil, outsideSinkReject("yq", "non_sink_option", "--arg")
			}
			name, val := opt.Values[0].Value, opt.Values[1].Value
			if !isValidYqVarName(name) {
				return nil, outsideSinkReject("yq", "non_sink_option", "--arg")
			}
			if seenArgs[name] {
				// As in jq, the first binding of a name counts.
				continue
			}
			seenArgs[name] = true
			edit.Variables = append(edit.Variables, nativejq.Variable{Name: name, Value: markReferences(val, edit.mark)})
			if ids := referenceIDs(val); len(ids) > 0 {
				secrets = append(secrets, SecretVariable{Name: name, IDs: ids})
			}
		case "-y", "-Y":
			explicitOutput = "yaml"
		case "-t", "-T":
			explicitOutput = "toml"
		default:
			// Reject -n, -e, -r, -P, -N, -0, -j, -I, -c, -s, -S, -a, -R, --tab,
			// --argjson, --slurpfile, --rawfile, --args, --jsonargs, --raw-output0,
			// --stream, etc.
			return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
		}
	}

	if !inPlace {
		return nil, outsideSinkReject("yq", "builtin_argument", "yq")
	}
	if explicitOutput != "" && explicitOutput != "auto" && explicitInput != "" && explicitInput != "auto" && explicitOutput != explicitInput {
		// Reject format conversion on secret-bearing invocations.
		return nil, outsideSinkReject("yq", "non_sink_option", "-o")
	}

	operands := bound.Operands()
	if len(operands) > 0 {
		switch operands[0].Value {
		case "eval", "e":
			operands = operands[1:]
		case "eval-all", "ea":
			return nil, outsideSinkReject("yq", "builtin_argument", operands[0].Value)
		}
	}

	expr := exprFlag
	if !hasExprFlag {
		if len(operands) < 2 {
			return nil, outsideSinkReject("yq", "builtin_argument", "yq")
		}
		expr = operands[0].Value
		operands = operands[1:]
	}
	if len(operands) != 1 {
		return nil, outsideSinkReject("yq", "path", "path")
	}
	target := operands[0]
	if target.Value == "" || target.Value == "-" || target.ProcessSubstitution() != nil {
		return nil, outsideSinkReject("yq", "path", "path")
	}
	if secretmatch.ContainsReferenceToken(target.Value) || secretmatch.ContainsMalformedReferenceToken(target.Value) {
		return nil, outsideSinkReject("yq", "path", "path")
	}

	if err := edit.compose(expr, secrets); err != nil {
		return nil, err
	}
	format := explicitInput
	if format == "" || format == "auto" {
		format = explicitOutput
	}
	if format == "auto" {
		format = ""
	}
	if format != "" {
		// If -o was given without -p, ensure it matches the inferred file format.
		detected, detErr := nativejq.DetectFormat(target.Value, "")
		if detErr == nil && detected != "auto" && explicitOutput != "" && explicitOutput != "auto" && explicitOutput != detected {
			return nil, outsideSinkReject("yq", "non_sink_option", "-o")
		}
	}
	edit.ExplicitFormat = format

	return &Request{
		Kind:         KindDocumentEdit,
		Command:      "yq",
		Target:       target.Value,
		DocumentEdit: edit,
	}, nil
}

func isAllowedYqSinkFormat(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "auto", "a", "json", "yaml", "yml", "toml":
		return true
	default:
		return false
	}
}

func normalizeYqSinkFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "a", "auto":
		return "auto"
	case "yml":
		return "yaml"
	default:
		return strings.ToLower(strings.TrimSpace(format))
	}
}

func isValidYqVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}
