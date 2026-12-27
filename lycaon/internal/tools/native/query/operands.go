package query

import (
	"context"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// queryOperands is the one reading of a jq or yq command's operands. Path
// review and the evaluators both use it, so a file is never read as an
// expression by one and as a file by the other.
type queryOperands struct {
	// query is the filter or expression operand, when no option supplies it.
	query *commandprogram.Field
	files commandprogram.Fields
	// positional are the values after --args or --jsonargs.
	positional []positionalValue
	// evaluateAll is yq's eval-all word.
	evaluateAll bool
}

type positionalValue struct {
	text string
	json bool
}

func readOperands(ctx context.Context, argv commandprogram.BoundArgv, paths *projectpaths.ProgramPaths) (queryOperands, error) {
	switch {
	case argv.Command == "jq-edit":
		return queryOperands{}, nil
	case argv.Command == "yq" && !pythonYqForm(argv):
		return yqOperands(ctx, argv, paths)
	}
	return jqOperands(argv), nil
}

// jqOperands is jq's operand rule: the first operand is the filter unless -f
// names a filter file; operands after --args or --jsonargs are positional
// values; the rest are input files.
func jqOperands(argv commandprogram.BoundArgv) queryOperands {
	var out queryOperands
	_, haveQuery := argv.Last("-f")
	positional := ""
	for _, item := range argv.Items {
		switch {
		case item.Option != nil:
			if item.Option.Key == "--args" || item.Option.Key == "--jsonargs" {
				positional = item.Option.Key
			}
		case !haveQuery:
			out.query, haveQuery = item.Operand, true
		case positional != "":
			out.positional = append(out.positional, positionalValue{text: item.Operand.Value, json: positional == "--jsonargs"})
		default:
			out.files = append(out.files, *item.Operand)
		}
	}
	return out
}

// yqOperands is yq's operand rule: an optional eval/eval-all word, then the
// expression unless --expression gives it or the first word is "-" or a file.
func yqOperands(ctx context.Context, argv commandprogram.BoundArgv, paths *projectpaths.ProgramPaths) (queryOperands, error) {
	var out queryOperands
	operands := argv.Operands()
	if len(operands) > 0 {
		switch operands[0].Value {
		case "eval", "e":
			operands = operands[1:]
		case "eval-all", "ea":
			out.evaluateAll, operands = true, operands[1:]
		}
	}
	if _, explicit := argv.Last("--expression"); !explicit && len(operands) > 0 && operands[0].Value != "-" && operands[0].ProcessSubstitution() == nil {
		file, err := yqImplicitFile(ctx, paths, argv, operands[0])
		if err != nil {
			return queryOperands{}, err
		}
		if !file {
			out.query, operands = &operands[0], operands[1:]
		}
	}
	out.files = operands
	return out, nil
}
