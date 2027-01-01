package commandprogram

import (
	"context"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// evaluatorBuiltin is one name the evaluator handles itself. control marks a
// reserved word that changes evaluator state and that a function cannot
// shadow; run executes it in process (nil hands it to its owner); local
// reports an invocation with no stream operation of its own.
type evaluatorBuiltin struct {
	control bool
	run     func(ctx context.Context, f *frame, s commandsurface.Statement, name string, fields Fields) (signal, error)
	local   func(o *evaluatorOperation) bool
}

// evaluatorBuiltins is the one table of evaluator-run names; syntax forms
// ("((", "[[") carry only their local-state rule.
var evaluatorBuiltins map[string]evaluatorBuiltin

// evaluatorSyntax are statement forms in the table that are not invocable names.
var evaluatorSyntax = map[string]bool{"((": true, "[[": true, "trap": true}

func init() {
	always := func(*evaluatorOperation) bool { return true }
	control := evaluatorBuiltin{control: true, local: always}
	booleans := evaluatorBuiltin{
		run: func(ctx context.Context, f *frame, s commandsurface.Statement, name string, fields Fields) (signal, error) {
			return signal{}, f.inProcess(ctx, s, name, func(context.Context, toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
				return BooleanBuiltin(ctx, name, fields.Values()[1:])
			})
		},
		local: func(o *evaluatorOperation) bool { return len(o.fields) == 1 },
	}
	colon := booleans
	colon.local = func(o *evaluatorOperation) bool { return !(len(o.fields) == 2 && o.fields[1].Value == "--help") }
	test := evaluatorBuiltin{
		run: func(ctx context.Context, f *frame, s commandsurface.Statement, name string, fields Fields) (signal, error) {
			return signal{}, f.inProcess(ctx, s, name, func(ctx context.Context, inv toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
				result, err := f.predicates().TestBuiltin(ctx, inv, name, fields.Values()[1:])
				if stop, stopped := f.unanswered(ctx, s.SyntaxLocation, err); stopped {
					return ownerResult(err), stop
				}
				return result, err
			})
		},
		local: func(o *evaluatorOperation) bool {
			for _, f := range o.fields[1:] {
				if predicateFileUnary(f.Value) {
					return false
				}
			}
			return true
		},
	}
	evaluatorBuiltins = map[string]evaluatorBuiltin{
		"exit": control, "return": control, "break": control, "continue": control,
		"true": booleans, "false": booleans, ":": colon,
		"test": test, "[": test,
		"eval": {run: func(ctx context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return f.eval(ctx, s, fields)
		}},
		"source": {run: func(ctx context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return signal{}, f.source(ctx, s, fields)
		}},
		CheckCommand: {run: func(ctx context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return signal{}, f.verify(ctx, s, fields)
		}},
		"unset": {local: always, run: func(_ context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return signal{}, f.unset(s, fields)
		}},
		"set": {local: always, run: func(_ context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return signal{}, f.setOptions(s, fields)
		}},
		"read": {run: func(ctx context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return signal{}, f.readBuiltin(ctx, s, fields)
		}},
		"ulimit": {run: func(ctx context.Context, f *frame, s commandsurface.Statement, _ string, fields Fields) (signal, error) {
			return signal{}, runUlimit(ctx, f, s, fields)
		}},
		"export": {local: always},
		"trap":   {local: always},
		"((":     {local: always},
		"[[": {local: func(o *evaluatorOperation) bool {
			c, ok := o.statement.Command.(commandsurface.TestExpression)
			return ok && !testNodeUsesFiles(c.Expression)
		}},
	}
}

// EvaluatorBuiltin reports names the evaluator runs itself, before any
// dispatch: control, status, test, variable and source built-ins.
func EvaluatorBuiltin(name string) bool {
	_, ok := evaluatorBuiltins[name]
	return ok && !evaluatorSyntax[name]
}

func controlBuiltin(name string) bool { return evaluatorBuiltins[name].control }
