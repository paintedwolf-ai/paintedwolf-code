package managedwrite

import (
	"slices"
	"strconv"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
)

// ParseYqRequest validates and compiles a secret-bearing native yq -i --arg
// invocation into a typed ScalarAssignment request. Reference-bearing --arg
// values remain opaque markers; neither gojq nor yqlib ever receives secret
// bytes.
func ParseYqRequest(bound commandprogram.BoundArgv, rawArgv commandprogram.Fields) (*Request, error) {
	_, malformed := InspectArgvSecrets(rawArgv)
	if malformed {
		return nil, malformedRefReject("yq")
	}

	var (
		inPlace        bool
		exprFlag       string
		hasExprFlag    bool
		explicitInput  string
		explicitOutput string
		secretArgs     = map[string]string{}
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
			val := opt.Values[0].Value
			if secretmatch.ContainsReferenceToken(val) {
				return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
			}
			exprFlag = val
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
			if !isValidYqVarName(name) || secretmatch.ContainsReferenceToken(name) || seenArgs[name] {
				return nil, outsideSinkReject("yq", "non_sink_option", "--arg")
			}
			seenArgs[name] = true
			if secretmatch.ContainsReferenceToken(val) {
				id, ok := secretmatch.ParseReferenceToken(val)
				if !ok {
					return nil, outsideSinkReject("yq", "non_sink_option", "--arg")
				}
				secretArgs[name] = id
			} else {
				// Non-secret --arg bindings are not permitted in the restricted
				// secret sink so arbitrary filters cannot mix values.
				return nil, outsideSinkReject("yq", "non_sink_option", "--arg")
			}
		default:
			// Reject -n, -e, -r, -P, -N, -0, -j, -I, -y, -Y, -c, -s, -S, -a,
			// -R, --tab, --argjson, --slurpfile, --rawfile, --args, --jsonargs,
			// --raw-output0, --stream, etc.
			return nil, outsideSinkReject("yq", "non_sink_option", opt.Key)
		}
	}

	if !inPlace || len(secretArgs) == 0 {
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
		if secretmatch.ContainsReferenceToken(expr) {
			return nil, outsideSinkReject("yq", "builtin_argument", "expression")
		}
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

	parsed, err := parseYqSinkExpression(expr, secretArgs)
	if err != nil {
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
	parsed.ExplicitFormat = format

	return &Request{
		Kind:         KindScalarAssign,
		Command:      "yq",
		Target:       target.Value,
		ScalarAssign: parsed,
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

func hasUnsupportedQueryMetadata(q *gojq.Query) bool {
	return q == nil || q.Meta != nil || len(q.Imports) > 0 || len(q.FuncDefs) > 0
}

// parseYqSinkExpression accepts ONLY:
//   - `<literalPath> = $<newVar>`
//   - `select(<literalPath> == $<oldVar>) | <literalPath> = $<newVar>`
//     (or `select($<oldVar> == <literalPath>) | <literalPath> = $<newVar>`)
//
// with identical literal paths and distinct bound secret variables.
func parseYqSinkExpression(expr string, secretArgs map[string]string) (*ScalarAssignment, error) {
	q, err := gojq.Parse(expr)
	if err != nil || hasUnsupportedQueryMetadata(q) {
		return nil, outsideSinkReject("yq", "builtin_argument", "expression")
	}

	var (
		assignQuery *gojq.Query
		guardPath   []nativejq.ScalarPathStep
		oldVar      string
	)
	switch q.Op {
	case gojq.OpAssign:
		assignQuery = q
	case gojq.OpPipe:
		if q.Left == nil || q.Right == nil || q.Right.Op != gojq.OpAssign {
			return nil, outsideSinkReject("yq", "builtin_argument", "expression")
		}
		var ok bool
		guardPath, oldVar, ok = parseSelectEqualityGuard(q.Left)
		if !ok {
			return nil, outsideSinkReject("yq", "builtin_argument", "expression")
		}
		assignQuery = q.Right
	default:
		return nil, outsideSinkReject("yq", "builtin_argument", "expression")
	}

	assignPath, newVar, ok := parseScalarAssignQuery(assignQuery)
	if !ok {
		return nil, outsideSinkReject("yq", "builtin_argument", "expression")
	}
	if oldVar != "" {
		if oldVar == newVar || !slices.Equal(guardPath, assignPath) {
			return nil, outsideSinkReject("yq", "builtin_argument", "expression")
		}
	}

	newID, ok := secretArgs[newVar]
	if !ok {
		return nil, outsideSinkReject("yq", "builtin_argument", "expression")
	}
	var oldID string
	expectedArgs := 1
	if oldVar != "" {
		oldID, ok = secretArgs[oldVar]
		if !ok {
			return nil, outsideSinkReject("yq", "builtin_argument", "expression")
		}
		expectedArgs = 2
	}
	if len(secretArgs) != expectedArgs {
		// Reject unused/extra secret --arg bindings.
		return nil, outsideSinkReject("yq", "non_sink_option", "--arg")
	}

	return &ScalarAssignment{
		Query:    expr,
		Path:     assignPath,
		NewRefID: newID,
		OldRefID: oldID,
	}, nil
}

func parseScalarAssignQuery(q *gojq.Query) ([]nativejq.ScalarPathStep, string, bool) {
	if hasUnsupportedQueryMetadata(q) || q.Op != gojq.OpAssign || q.Term != nil {
		return nil, "", false
	}
	path, ok := parseLiteralPathQuery(q.Left)
	if !ok {
		return nil, "", false
	}
	varName, ok := parseVarRefQuery(q.Right)
	if !ok {
		return nil, "", false
	}
	return path, varName, true
}

func parseSelectEqualityGuard(q *gojq.Query) ([]nativejq.ScalarPathStep, string, bool) {
	if hasUnsupportedQueryMetadata(q) || q.Op != 0 || q.Term == nil {
		return nil, "", false
	}
	term := q.Term
	if term.Type != gojq.TermTypeFunc || term.Func == nil || term.Func.Name != "select" || len(term.Func.Args) != 1 || len(term.SuffixList) != 0 {
		return nil, "", false
	}
	cond := term.Func.Args[0]
	if hasUnsupportedQueryMetadata(cond) || cond.Op != gojq.OpEq || cond.Term != nil {
		return nil, "", false
	}
	if path, ok := parseLiteralPathQuery(cond.Left); ok {
		if varName, ok2 := parseVarRefQuery(cond.Right); ok2 {
			return path, varName, true
		}
	}
	if varName, ok := parseVarRefQuery(cond.Left); ok {
		if path, ok2 := parseLiteralPathQuery(cond.Right); ok2 {
			return path, varName, true
		}
	}
	return nil, "", false
}

func parseVarRefQuery(q *gojq.Query) (string, bool) {
	if hasUnsupportedQueryMetadata(q) || q.Op != 0 || q.Term == nil {
		return "", false
	}
	term := q.Term
	if term.Type != gojq.TermTypeFunc || term.Func == nil || len(term.Func.Args) != 0 || len(term.SuffixList) != 0 {
		return "", false
	}
	if !strings.HasPrefix(term.Func.Name, "$") {
		return "", false
	}
	name := strings.TrimPrefix(term.Func.Name, "$")
	if !isValidYqVarName(name) {
		return "", false
	}
	return name, true
}

func parseLiteralPathQuery(q *gojq.Query) ([]nativejq.ScalarPathStep, bool) {
	if hasUnsupportedQueryMetadata(q) || q.Op != 0 || q.Term == nil {
		return nil, false
	}
	term := q.Term
	var steps []nativejq.ScalarPathStep
	switch term.Type {
	case gojq.TermTypeIndex:
		step, ok := parseLiteralIndex(term.Index)
		if !ok {
			return nil, false
		}
		steps = append(steps, step)
	case gojq.TermTypeIdentity:
		// `.` followed by suffixes like `.["foo"][0]`
	default:
		return nil, false
	}
	for _, suffix := range term.SuffixList {
		if suffix == nil || suffix.Optional || suffix.Iter || suffix.Index == nil {
			return nil, false
		}
		step, ok := parseLiteralIndex(suffix.Index)
		if !ok {
			return nil, false
		}
		steps = append(steps, step)
	}
	if len(steps) == 0 {
		return nil, false
	}
	return steps, true
}

func parseLiteralIndex(idx *gojq.Index) (nativejq.ScalarPathStep, bool) {
	if idx == nil || idx.IsSlice || idx.End != nil {
		return nativejq.ScalarPathStep{}, false
	}
	if idx.Name != "" {
		return nativejq.ScalarPathStep{Key: idx.Name}, true
	}
	if idx.Str != nil {
		if len(idx.Str.Queries) > 0 {
			return nativejq.ScalarPathStep{}, false
		}
		return nativejq.ScalarPathStep{Key: idx.Str.Str}, true
	}
	if idx.Start != nil {
		return parseLiteralBracketQuery(idx.Start)
	}
	return nativejq.ScalarPathStep{}, false
}

func parseLiteralBracketQuery(q *gojq.Query) (nativejq.ScalarPathStep, bool) {
	if hasUnsupportedQueryMetadata(q) || q.Op != 0 || q.Term == nil || len(q.Term.SuffixList) != 0 {
		return nativejq.ScalarPathStep{}, false
	}
	switch q.Term.Type {
	case gojq.TermTypeString:
		if q.Term.Str == nil || len(q.Term.Str.Queries) > 0 {
			return nativejq.ScalarPathStep{}, false
		}
		return nativejq.ScalarPathStep{Key: q.Term.Str.Str}, true
	case gojq.TermTypeNumber:
		n, err := strconv.Atoi(q.Term.Number)
		if err != nil || n < 0 {
			return nativejq.ScalarPathStep{}, false
		}
		return nativejq.ScalarPathStep{Index: n, IsIndex: true}, true
	default:
		return nativejq.ScalarPathStep{}, false
	}
}
