package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/textsearch"
)

type rtValKind int

const (
	rtValBool rtValKind = iota
	rtValInt
	rtValString
	rtValList
	rtValRegex
)

type rtVal struct {
	Kind      rtValKind
	Bool      bool
	Int       int64
	Str       string
	List      []rtVal
	Regex     textsearch.PosixRegex
	RegexFold bool
}

func rtBool(b bool) rtVal        { return rtVal{Kind: rtValBool, Bool: b} }
func rtInt(i int64) rtVal        { return rtVal{Kind: rtValInt, Int: i} }
func rtString(s string) rtVal    { return rtVal{Kind: rtValString, Str: s} }
func rtList(items []rtVal) rtVal { return rtVal{Kind: rtValList, List: items} }
func rtRegex(s string, rx textsearch.PosixRegex, fold bool) rtVal {
	return rtVal{Kind: rtValRegex, Str: s, Regex: rx, RegexFold: fold}
}

func (v rtVal) truthy() bool { return v.Kind != rtValBool || v.Bool }

func (v rtVal) emptyList() bool { return v.Kind == rtValList && len(v.List) == 0 }

func (v rtVal) equal(other rtVal) bool {
	if v.Kind != other.Kind || v.Bool != other.Bool || v.Int != other.Int || v.Str != other.Str ||
		v.RegexFold != other.RegexFold || len(v.List) != len(other.List) {
		return false
	}
	for i := range v.List {
		if !v.List[i].equal(other.List[i]) {
			return false
		}
	}
	return true
}

// String renders v as an expression would spell it.
func (v rtVal) String() string {
	switch v.Kind {
	case rtValBool:
		return spellRTBool(v.Bool)
	case rtValInt:
		return strconv.FormatInt(v.Int, 10)
	case rtValString:
		return spellRTString(v.Str)
	case rtValRegex:
		return spellRTRegex(v.Str, v.RegexFold)
	default:
		return "(" + joinRTValues(v.List) + ")"
	}
}

func joinRTValues(values []rtVal) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = value.String()
	}
	return strings.Join(parts, " ")
}

// rtEvalError is a failure of the expression itself, not of the host.
type rtEvalError struct {
	kind   string
	detail string
}

func (e *rtEvalError) Error() string {
	stage := map[string]string{"filter": "QUALIFYING", "sorter": "SORTING", "formatter": "FORMATTING"}[e.kind]
	return "GOT ERROR in " + stage + ": " + e.detail
}

// rtProgram is one checked expression and the terms its kind may use.
type rtProgram struct {
	kind  string
	root  *rtExpr
	terms map[string]rtOperator
}

// compileRTProgram reads source and rejects calls to terms the kind does not
// have, before any tag is read.
func compileRTProgram(inv *invocation, kind, source string, limits readtagsExprLimits, ledger *rtMemoryLedger) (*rtProgram, error) {
	root, err := parseReadtagsExpr(source, limits, ledger)
	if err != nil {
		return nil, err
	}
	program := &rtProgram{kind: kind, root: root, terms: map[string]rtOperator{}}
	for _, term := range inv.spec.Expressions.Terms {
		for _, name := range term.Names {
			if term.In(kind) {
				program.terms[name] = rtOperators[name]
			}
		}
	}
	if root.Kind == rtExprList && len(root.List) == 0 {
		return nil, &rtExprParseError{Offset: root.Start, Detail: "empty call"}
	}
	engine := textsearch.POSIXEngine{Limits: inv.owners.regex}
	if err := program.check(inv.ctx, root, engine, inv.stderr); err != nil {
		return nil, err
	}
	return program, nil
}

// operator resolves a term. The & form of a $ term reads the second tag, so it
// exists wherever & itself does.
func (p *rtProgram) operator(name string) (op rtOperator, second, ok bool) {
	op, ok = p.terms[name]
	if field, second := strings.CutPrefix(name, "&"); second {
		if _, hasSecond := p.terms["&"]; !hasSecond {
			return rtOperator{}, false, false
		}
		op, ok = p.terms["$"+field]
		return op, true, ok
	}
	return op, false, ok
}

func (p *rtProgram) check(ctx context.Context, expr *rtExpr, engine textsearch.POSIXEngine, stderr io.Writer) error {
	if expr.Kind == rtExprRegex {
		rx, err := compileRTRegex(ctx, engine, expr.Str, expr.RegexFold)
		if err != nil {
			return err
		}
		expr.Regex = rx
		return nil
	}
	if expr.Kind != rtExprList || len(expr.List) == 0 {
		return nil
	}
	head := expr.List[0]
	if head.Kind == rtExprSymbol {
		if _, _, ok := p.operator(head.Str); !ok {
			return &rtExprParseError{Offset: head.Start, Detail: "unbound-variable: " + head.Str}
		}
	}
	for _, item := range expr.List {
		if err := p.check(ctx, item, engine, stderr); err != nil {
			return err
		}
	}
	if head.Kind == rtExprSymbol && head.Str == "printX" && len(expr.List) > 1 {
		_, err := fmt.Fprintln(stderr, formatRTExpr(expr.List[1]))
		return err
	}
	return nil
}

func compileRTRegex(ctx context.Context, engine textsearch.POSIXEngine, pattern string, fold bool) (textsearch.PosixRegex, error) {
	if fold {
		return engine.CompileFolded(ctx, pattern, true)
	}
	return engine.Compile(ctx, pattern, true)
}

type rtEvaluator struct {
	ctx             context.Context
	program         *rtProgram
	engine          textsearch.POSIXEngine
	stderr          io.Writer
	ledger          *rtMemoryLedger
	scratchReleases []func()
	first, second   *tagEntry
}

func newRTEvaluator(inv *invocation, program *rtProgram, ledger *rtMemoryLedger) *rtEvaluator {
	return &rtEvaluator{
		ctx: inv.ctx, program: program, engine: textsearch.POSIXEngine{Limits: inv.owners.regex},
		stderr: inv.stderr, ledger: ledger,
	}
}

// run evaluates the program for one tag, or for two in a sorter. The value may
// share scratch memory until releaseScratch.
func (ev *rtEvaluator) run(first, second *tagEntry) (rtVal, error) {
	if err := ev.ctx.Err(); err != nil {
		return rtVal{}, err
	}
	ev.first, ev.second = first, second
	return ev.eval(ev.program.root)
}

func (ev *rtEvaluator) reserveScratch(n int64) error {
	release, err := ev.ledger.reserve(n)
	if err != nil {
		return err
	}
	ev.scratchReleases = append(ev.scratchReleases, release)
	return nil
}

func (ev *rtEvaluator) releaseScratch() {
	for i := len(ev.scratchReleases) - 1; i >= 0; i-- {
		ev.scratchReleases[i]()
	}
	ev.scratchReleases = ev.scratchReleases[:0]
}

func (ev *rtEvaluator) errf(format string, args ...any) error {
	return &rtEvalError{kind: ev.program.kind, detail: fmt.Sprintf(format, args...)}
}

func (ev *rtEvaluator) regex(pattern string, fold bool) (rtVal, error) {
	cost := max(int64(len(pattern))*8, 256)
	if err := ev.reserveScratch(cost); err != nil {
		return rtVal{}, err
	}
	rx, err := compileRTRegex(ev.ctx, ev.engine, pattern, fold)
	if err != nil {
		return rtVal{}, err
	}
	return rtVal{Kind: rtValRegex, Str: pattern, Regex: rx, RegexFold: fold}, nil
}

func (ev *rtEvaluator) eval(expr *rtExpr) (rtVal, error) {
	switch expr.Kind {
	case rtExprBool:
		return rtBool(expr.Bool), nil
	case rtExprInt:
		return rtInt(expr.Int), nil
	case rtExprString:
		return rtString(expr.Str), nil
	case rtExprRegex:
		return rtRegex(expr.Str, expr.Regex, expr.RegexFold), nil
	case rtExprSymbol:
		return ev.call(expr.Str, nil)
	default:
		if len(expr.List) == 0 {
			return rtList(nil), nil
		}
		head, args := expr.List[0], expr.List[1:]
		if head.Kind == rtExprSymbol {
			return ev.call(head.Str, args)
		}
		callee, err := ev.eval(head)
		if err != nil {
			return rtVal{}, err
		}
		if callee.Kind != rtValRegex {
			return rtVal{}, ev.errf("callable-required: %s", callee)
		}
		return ev.matchRegex(callee, args)
	}
}

// evalArgs evaluates arguments last to first, as readtags does, which shows in
// the order print writes.
func (ev *rtEvaluator) evalArgs(args []*rtExpr) ([]rtVal, error) {
	values := make([]rtVal, len(args))
	for i := len(args) - 1; i >= 0; i-- {
		var err error
		if values[i], err = ev.eval(args[i]); err != nil {
			return nil, err
		}
	}
	return values, nil
}

func (ev *rtEvaluator) call(name string, args []*rtExpr) (rtVal, error) {
	op, second, ok := ev.program.operator(name)
	if !ok {
		return rtVal{}, ev.errf("unbound-variable: %s", name)
	}
	if len(args) < op.min {
		return rtVal{}, ev.errf("too-few-arguments: %s", name)
	}
	if op.form != nil {
		return op.form(ev, args)
	}
	values, err := ev.evalArgs(args)
	if err != nil {
		return rtVal{}, err
	}
	var value rtVal
	if op.tag != nil {
		entry := ev.first
		if second {
			entry = ev.second
		}
		value, err = op.tag(entry, values)
	} else {
		value, err = op.apply(ev, values)
	}
	var refusal rtRefusal
	if errors.As(err, &refusal) {
		return rtVal{}, ev.errf("%s: %s", string(refusal), name)
	}
	return value, err
}

// matchRegex applies a pattern. Without a group the value is whether it
// matches; with one it is that group's text, or the third argument when the
// pattern does not match.
func (ev *rtEvaluator) matchRegex(rx rtVal, args []*rtExpr) (rtVal, error) {
	if len(args) == 0 {
		return rtVal{}, ev.errf("too-few-arguments: %s", rx)
	}
	if len(args) > 3 {
		return rtVal{}, ev.errf("too-many-arguments: %s", rx)
	}
	values, err := ev.evalArgs(args)
	if err != nil {
		return rtVal{}, err
	}
	refuse := func(reason string) (rtVal, error) {
		return rtVal{}, ev.errf("%s: (%s %s)", reason, rx, joinRTValues(values))
	}
	if values[0].Kind != rtValString || (len(values) > 1 && values[1].Kind != rtValInt) {
		return refuse(string(rtWrongType))
	}
	if len(values) > 1 && values[1].Int < 1 {
		return refuse("wrong-regex-group")
	}
	match, err := rx.Regex.Find(ev.ctx, []byte(values[0].Str), 0)
	if err != nil {
		return rtVal{}, err
	}
	switch {
	case len(values) == 1:
		return rtBool(match != nil), nil
	case match == nil && len(values) == 3:
		return values[2], nil
	case match == nil:
		return rtBool(false), nil
	}
	group := values[1].Int
	if group > int64(rx.Regex.Groups()) || match[2*group] < 0 {
		return refuse("wrong-regex-group")
	}
	return rtString(values[0].Str[match[2*group]:match[2*group+1]]), nil
}

// writeFormatted writes a formatter's value: text and numbers as they are, #t
// as a line end and #f as nothing. A list ends at its first empty list.
func (ev *rtEvaluator) writeFormatted(v rtVal, write func(...string) error) error {
	switch {
	case v.Kind == rtValBool && v.Bool:
		return write("\n")
	case v.Kind == rtValBool:
		return nil
	case v.Kind == rtValInt:
		return write(strconv.FormatInt(v.Int, 10))
	case v.Kind == rtValString:
		return write(v.Str)
	case v.Kind == rtValList && len(v.List) > 0:
		for _, item := range v.List {
			if item.emptyList() {
				return nil
			}
			if err := ev.writeFormatted(item, write); err != nil {
				return err
			}
		}
		return nil
	default:
		return ev.errf("unexpected-value: %s", v)
	}
}
