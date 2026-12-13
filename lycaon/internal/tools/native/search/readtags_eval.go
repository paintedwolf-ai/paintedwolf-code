package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/tools"
)

type rtEvalMode int

const (
	rtModeFilter rtEvalMode = iota
	rtModeSorter
	rtModeFormatter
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
	Kind        rtValKind
	Bool        bool
	Int         int64
	Str         string
	List        []rtVal
	CommaJoined bool
	Regex       textsearch.PosixRegex
	RegexPat    string
	RegexFold   bool
}

func rtBool(b bool) rtVal     { return rtVal{Kind: rtValBool, Bool: b} }
func rtInt(i int64) rtVal     { return rtVal{Kind: rtValInt, Int: i} }
func rtString(s string) rtVal { return rtVal{Kind: rtValString, Str: s} }
func rtList(items []rtVal, commaJoined bool) rtVal {
	return rtVal{Kind: rtValList, List: items, CommaJoined: commaJoined}
}

func (v rtVal) truthy() bool {
	return !(v.Kind == rtValBool && !v.Bool)
}

func (v rtVal) equal(other rtVal) bool {
	if v.Kind != other.Kind {
		return false
	}
	switch v.Kind {
	case rtValBool:
		return v.Bool == other.Bool
	case rtValInt:
		return v.Int == other.Int
	case rtValString:
		return v.Str == other.Str
	case rtValList:
		if len(v.List) != len(other.List) {
			return false
		}
		for i := range v.List {
			if !v.List[i].equal(other.List[i]) {
				return false
			}
		}
		return true
	case rtValRegex:
		return v.RegexPat == other.RegexPat && v.RegexFold == other.RegexFold
	default:
		return false
	}
}

func (v rtVal) debugString() string {
	switch v.Kind {
	case rtValBool:
		if v.Bool {
			return "#t"
		}
		return "#f"
	case rtValInt:
		return strconv.FormatInt(v.Int, 10)
	case rtValString:
		return strconv.Quote(v.Str)
	case rtValList:
		parts := make([]string, len(v.List))
		for i, item := range v.List {
			parts[i] = item.debugString()
		}
		return "(" + strings.Join(parts, " ") + ")"
	case rtValRegex:
		if v.RegexFold {
			return "#/" + v.RegexPat + "/i"
		}
		return "#/" + v.RegexPat + "/"
	default:
		return ""
	}
}

type rtEvalError struct {
	Mode   rtEvalMode
	Detail string
}

func (e *rtEvalError) Error() string {
	var stage string
	switch e.Mode {
	case rtModeFilter:
		stage = "QUALIFYING"
	case rtModeSorter:
		stage = "SORTING"
	case rtModeFormatter:
		stage = "FORMATTING"
	default:
		stage = "EVAL"
	}
	return fmt.Sprintf("GOT ERROR in %s: %s", stage, e.Detail)
}

type rtEvaluator struct {
	ctx             context.Context
	mode            rtEvalMode
	limits          readtagsExprLimits
	engine          textsearch.POSIXEngine
	stderr          io.Writer
	ledger          *rtMemoryLedger
	scratchReleases []func()
	steps           int64
	rxCache         map[string]textsearch.PosixRegex
}

func newRTEvaluator(ctx context.Context, mode rtEvalMode, limits readtagsExprLimits, engine textsearch.POSIXEngine, stderr io.Writer, ledger *rtMemoryLedger) *rtEvaluator {
	if stderr == nil {
		stderr = io.Discard
	}
	return &rtEvaluator{
		ctx:     ctx,
		mode:    mode,
		limits:  limits,
		engine:  engine,
		stderr:  stderr,
		ledger:  ledger,
		rxCache: make(map[string]textsearch.PosixRegex),
	}
}

func (ev *rtEvaluator) reserveScratch(n int64) error {
	if ev.ledger == nil || n <= 0 {
		return nil
	}
	rel, err := ev.ledger.reserve(n)
	if err != nil {
		return err
	}
	ev.scratchReleases = append(ev.scratchReleases, rel)
	return nil
}

func (ev *rtEvaluator) releaseScratch() {
	for i := len(ev.scratchReleases) - 1; i >= 0; i-- {
		ev.scratchReleases[i]()
	}
	ev.scratchReleases = ev.scratchReleases[:0]
}

func (ev *rtEvaluator) errf(format string, args ...any) error {
	return &rtEvalError{Mode: ev.mode, Detail: fmt.Sprintf(format, args...)}
}

func (ev *rtEvaluator) chargeStep() error {
	ev.steps++
	if ev.limits.MaxEvalSteps > 0 && ev.steps > ev.limits.MaxEvalSteps {
		return tools.CommandLimitExceeded("readtags_expr_work", ev.limits.MaxEvalSteps, ev.steps)
	}
	if ev.steps&255 == 0 {
		if err := ev.ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (ev *rtEvaluator) compileRegex(pattern string, fold bool) (textsearch.PosixRegex, error) {
	key := "0:" + pattern
	if fold {
		key = "1:" + pattern
	}
	if cached, ok := ev.rxCache[key]; ok {
		return cached, nil
	}
	var (
		rx  textsearch.PosixRegex
		err error
	)
	if fold {
		rx, err = ev.engine.CompileFolded(ev.ctx, pattern, true)
	} else {
		rx, err = ev.engine.Compile(ev.ctx, pattern, true)
	}
	if err != nil {
		return nil, err
	}
	ev.rxCache[key] = rx
	return rx, nil
}

func (ev *rtEvaluator) eval(expr *rtExpr, left *tagEntry, right *tagEntry) (rtVal, error) {
	if err := ev.chargeStep(); err != nil {
		return rtVal{}, err
	}
	if expr == nil {
		return rtList(nil, false), nil
	}
	switch expr.Kind {
	case rtExprBool:
		return rtBool(expr.Bool), nil
	case rtExprInt:
		return rtInt(expr.Int), nil
	case rtExprString:
		return rtString(expr.Str), nil
	case rtExprRegex:
		rx, err := ev.compileRegex(expr.Str, expr.RegexFold)
		if err != nil {
			return rtVal{}, err
		}
		return rtVal{Kind: rtValRegex, Regex: rx, RegexPat: expr.Str, RegexFold: expr.RegexFold}, nil
	case rtExprSymbol:
		return ev.evalSymbol(expr.Str, left, right)
	case rtExprList:
		if len(expr.List) == 0 {
			return rtList(nil, false), nil
		}
		return ev.evalCall(expr.List, left, right)
	default:
		return rtVal{}, ev.errf("unknown expression node")
	}
}

func (ev *rtEvaluator) evalSymbol(name string, left *tagEntry, right *tagEntry) (rtVal, error) {
	switch name {
	case "true":
		return rtBool(true), nil
	case "false":
		return rtBool(false), nil
	case "nil":
		return rtList(nil, false), nil
	}
	if strings.HasPrefix(name, "$") && len(name) > 1 {
		if left == nil {
			return rtBool(false), nil
		}
		return evalTagAccessor(name[1:], *left)
	}
	if strings.HasPrefix(name, "&") && len(name) > 1 {
		if ev.mode != rtModeSorter {
			return rtVal{}, ev.errf("unbound symbol: %s", name)
		}
		if right == nil {
			return rtBool(false), nil
		}
		return evalTagAccessor(name[1:], *right)
	}
	return rtVal{}, ev.errf("unbound symbol: %s", name)
}

func evalTagAccessor(field string, e tagEntry) (rtVal, error) {
	switch field {
	case "name":
		return rtString(e.Name), nil
	case "input":
		return rtString(e.File), nil
	case "pattern":
		if e.AddressPattern != "" {
			return rtString(e.AddressPattern), nil
		}
		return rtBool(false), nil
	case "line":
		if e.AddressLine > 0 {
			return rtInt(e.AddressLine), nil
		}
		return rtBool(false), nil
	case "kind":
		if e.Kind != "" {
			return rtString(e.Kind), nil
		}
		return rtBool(false), nil
	case "file":
		return rtBool(e.FileScope), nil
	case "end", "nth":
		if v, ok := tagEntryField(e, field); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return rtInt(n), nil
			}
		}
		return rtBool(false), nil
	case "access", "extras", "implementation", "language", "signature", "xpath":
		if v, ok := tagEntryField(e, field); ok {
			return rtString(v), nil
		}
		return rtBool(false), nil
	case "scope":
		if k, n, ok := tagEntryScope(e); ok {
			if k != "" {
				return rtString(k + ":" + n), nil
			}
			return rtString(n), nil
		}
		return rtBool(false), nil
	case "scope-kind":
		if k, _, ok := tagEntryScope(e); ok && k != "" {
			return rtString(k), nil
		}
		return rtBool(false), nil
	case "scope-name":
		if _, n, ok := tagEntryScope(e); ok && n != "" {
			return rtString(n), nil
		}
		return rtBool(false), nil
	case "typeref":
		if v, ok := tagEntryField(e, "typeref"); ok {
			return rtString(v), nil
		}
		return rtBool(false), nil
	case "typeref-kind":
		if k, _, ok := tagEntryTyperef(e); ok && k != "" {
			return rtString(k), nil
		}
		return rtBool(false), nil
	case "typeref-name":
		if _, n, ok := tagEntryTyperef(e); ok && n != "" {
			return rtString(n), nil
		}
		return rtBool(false), nil
	case "inherits", "roles":
		v, ok := tagEntryField(e, field)
		if !ok || v == "" {
			return rtBool(false), nil
		}
		parts := strings.Split(v, ",")
		items := make([]rtVal, len(parts))
		for i, p := range parts {
			items[i] = rtString(p)
		}
		return rtList(items, true), nil
	default:
		if v, ok := tagEntryField(e, field); ok {
			return rtString(v), nil
		}
		return rtBool(false), nil
	}
}

func (ev *rtEvaluator) evalCall(list []*rtExpr, left *tagEntry, right *tagEntry) (rtVal, error) {
	head := list[0]
	args := list[1:]

	// Regex literal or dynamic (string->regexp ...) in operator position.
	if head.Kind == rtExprRegex {
		rxVal, err := ev.eval(head, left, right)
		if err != nil {
			return rtVal{}, err
		}
		return ev.applyRegex(rxVal, args, left, right)
	}
	if head.Kind == rtExprList {
		fnVal, err := ev.eval(head, left, right)
		if err != nil {
			return rtVal{}, err
		}
		if fnVal.Kind == rtValRegex {
			return ev.applyRegex(fnVal, args, left, right)
		}
		return rtVal{}, ev.errf("callable required")
	}
	if head.Kind != rtExprSymbol {
		return rtVal{}, ev.errf("operator symbol required")
	}

	op := head.Str
	switch op {
	case "and":
		res := rtBool(true)
		for _, a := range args {
			v, err := ev.eval(a, left, right)
			if err != nil {
				return rtVal{}, err
			}
			if !v.truthy() {
				return rtBool(false), nil
			}
			res = v
		}
		return res, nil

	case "or":
		for _, a := range args {
			v, err := ev.eval(a, left, right)
			if err != nil {
				return rtVal{}, err
			}
			if v.truthy() {
				return v, nil
			}
		}
		return rtBool(false), nil

	case "if":
		if len(args) < 2 || len(args) > 3 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: if")
		}
		cond, err := ev.eval(args[0], left, right)
		if err != nil {
			return rtVal{}, err
		}
		if cond.truthy() {
			return ev.eval(args[1], left, right)
		}
		if len(args) == 3 {
			return ev.eval(args[2], left, right)
		}
		return rtBool(false), nil

	case "cond":
		for _, clause := range args {
			if clause.Kind != rtExprList || len(clause.List) == 0 {
				return rtVal{}, ev.errf("malformed cond clause")
			}
			test, err := ev.eval(clause.List[0], left, right)
			if err != nil {
				return rtVal{}, err
			}
			if test.truthy() {
				res := test
				for _, body := range clause.List[1:] {
					res, err = ev.eval(body, left, right)
					if err != nil {
						return rtVal{}, err
					}
				}
				return res, nil
			}
		}
		return rtBool(false), nil

	case "begin":
		res := rtBool(false)
		for _, a := range args {
			var err error
			res, err = ev.eval(a, left, right)
			if err != nil {
				return rtVal{}, err
			}
		}
		return res, nil

	case "begin0":
		if len(args) == 0 {
			return rtBool(false), nil
		}
		first, err := ev.eval(args[0], left, right)
		if err != nil {
			return rtVal{}, err
		}
		for _, a := range args[1:] {
			if _, err := ev.eval(a, left, right); err != nil {
				return rtVal{}, err
			}
		}
		return first, nil

	case "printX":
		if len(args) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: printX")
		}
		_, _ = fmt.Fprintln(ev.stderr, formatRTExpr(args[0]))
		return ev.eval(args[0], left, right)

	case "<or>":
		if ev.mode != rtModeSorter {
			return rtVal{}, ev.errf("unbound operator: <or>")
		}
		for _, a := range args {
			v, err := ev.eval(a, left, right)
			if err != nil {
				return rtVal{}, err
			}
			if v.Kind != rtValInt {
				return rtVal{}, ev.errf("integer-required: <or>")
			}
			if v.Int != 0 {
				return v, nil
			}
		}
		return rtInt(0), nil
	}

	// Eagerly evaluate arguments for all remaining operators.
	vals := make([]rtVal, len(args))
	for i, a := range args {
		v, err := ev.eval(a, left, right)
		if err != nil {
			return rtVal{}, err
		}
		vals[i] = v
	}

	return ev.evalBuiltin(op, vals, left, right)
}

func (ev *rtEvaluator) evalBuiltin(op string, vals []rtVal, left *tagEntry, right *tagEntry) (rtVal, error) {
	switch op {
	case "true":
		return rtBool(true), nil

	case "false":
		return rtBool(false), nil

	case "nil":
		return rtList(nil, false), nil

	case "not":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: not")
		}
		return rtBool(!vals[0].truthy()), nil

	case "null?":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: null?")
		}
		return rtBool(vals[0].Kind == rtValList && len(vals[0].List) == 0), nil

	case "eq?":
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: eq?")
		}
		return rtBool(vals[0].equal(vals[1])), nil

	case "<", ">", "<=", ">=":
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: %s", op)
		}
		if vals[0].Kind != rtValInt || vals[1].Kind != rtValInt {
			return rtVal{}, ev.errf("integer-required: %s", op)
		}
		a, b := vals[0].Int, vals[1].Int
		switch op {
		case "<":
			return rtBool(a < b), nil
		case ">":
			return rtBool(a > b), nil
		case "<=":
			return rtBool(a <= b), nil
		case ">=":
			return rtBool(a >= b), nil
		}

	case "+":
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: +")
		}
		if vals[0].Kind != rtValInt || vals[1].Kind != rtValInt {
			return rtVal{}, ev.errf("integer-required: +")
		}
		return rtInt(vals[0].Int + vals[1].Int), nil

	case "-":
		if len(vals) == 1 {
			if vals[0].Kind != rtValInt {
				return rtVal{}, ev.errf("integer-required: -")
			}
			return rtInt(-vals[0].Int), nil
		}
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: -")
		}
		if vals[0].Kind != rtValInt || vals[1].Kind != rtValInt {
			return rtVal{}, ev.errf("integer-required: -")
		}
		return rtInt(vals[0].Int - vals[1].Int), nil

	case "prefix?", "suffix?", "substr?", "downcase", "upcase", "tr", "length", "string-append", "concat", "string->regexp", "regexp-quote":
		return ev.evalStringBuiltin(op, vals)

	case "member":
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: member")
		}
		if vals[1].Kind != rtValList {
			return rtVal{}, ev.errf("wrong-type-argument: member")
		}
		for i, item := range vals[1].List {
			if vals[0].equal(item) {
				return rtList(vals[1].List[i:], vals[1].CommaJoined), nil
			}
		}
		return rtBool(false), nil

	case "print":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: print")
		}
		_, _ = fmt.Fprintln(ev.stderr, vals[0].debugString())
		return vals[0], nil

	case "println":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: println")
		}
		_, _ = fmt.Fprintln(ev.stderr, vals[0].debugString())
		return vals[0], nil

	case "list":
		if err := ev.reserveScratch(int64(len(vals)) * 32); err != nil {
			return rtVal{}, err
		}
		return rtList(vals, false), nil

	case "$", "&":
		if op == "&" && ev.mode != rtModeSorter {
			return rtVal{}, ev.errf("unbound operator: &")
		}
		if len(vals) < 1 || len(vals) > 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: %s", op)
		}
		if vals[0].Kind != rtValString {
			return rtVal{}, ev.errf("string-required: %s", op)
		}
		entry := left
		if op == "&" {
			entry = right
		}
		if entry != nil {
			if v, ok := tagEntryField(*entry, vals[0].Str); ok {
				return rtString(v), nil
			}
		}
		if len(vals) == 2 {
			return vals[1], nil
		}
		return rtBool(false), nil

	case "<>":
		if ev.mode != rtModeSorter {
			return rtVal{}, ev.errf("unbound operator: <>")
		}
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: <>")
		}
		return ev.compareValues(vals[0], vals[1])

	case "*-":
		if ev.mode != rtModeSorter {
			return rtVal{}, ev.errf("unbound operator: *-")
		}
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: *-")
		}
		if vals[0].Kind != rtValInt {
			return rtVal{}, ev.errf("integer-required: *-")
		}
		return rtInt(-vals[0].Int), nil

	default:
		return rtVal{}, ev.errf("unbound operator: %s", op)
	}
	return rtVal{}, ev.errf("unbound operator: %s", op)
}

func (ev *rtEvaluator) evalStringBuiltin(op string, vals []rtVal) (rtVal, error) {
	switch op {
	case "prefix?", "suffix?", "substr?":
		if len(vals) != 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: %s", op)
		}
		if vals[0].Kind == rtValBool && !vals[0].Bool {
			return rtBool(false), nil
		}
		if vals[0].Kind != rtValString || vals[1].Kind != rtValString {
			return rtVal{}, ev.errf("string-required: %s", op)
		}
		switch op {
		case "prefix?":
			return rtBool(strings.HasPrefix(vals[0].Str, vals[1].Str)), nil
		case "suffix?":
			return rtBool(strings.HasSuffix(vals[0].Str, vals[1].Str)), nil
		case "substr?":
			return rtBool(strings.Contains(vals[0].Str, vals[1].Str)), nil
		}

	case "downcase", "upcase":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: %s", op)
		}
		fn := strings.ToLower
		if op == "upcase" {
			fn = strings.ToUpper
		}
		if vals[0].Kind == rtValString {
			if err := ev.reserveScratch(int64(len(vals[0].Str))); err != nil {
				return rtVal{}, err
			}
			return rtString(fn(vals[0].Str)), nil
		}
		if vals[0].Kind == rtValList {
			total := int64(len(vals[0].List)) * 32
			for _, item := range vals[0].List {
				if item.Kind != rtValString {
					return rtVal{}, ev.errf("string-required: %s", op)
				}
				total += int64(len(item.Str))
			}
			if err := ev.reserveScratch(total); err != nil {
				return rtVal{}, err
			}
			out := make([]rtVal, len(vals[0].List))
			for i, item := range vals[0].List {
				out[i] = rtString(fn(item.Str))
			}
			return rtList(out, false), nil
		}
		return rtVal{}, ev.errf("wrong-type-argument: %s", op)

	case "tr":
		if len(vals) != 2 {
			return rtVal{}, ev.errf("unexpected-string-length: tr")
		}
		if vals[0].Kind != rtValString || vals[1].Kind != rtValString {
			return rtVal{}, ev.errf("string-required: tr")
		}
		runes := []rune(vals[1].Str)
		if len(runes) != 2 {
			return rtVal{}, ev.errf("unexpected-string-length: tr")
		}
		fromStr, toStr := string(runes[0]), string(runes[1])
		need := int64(len(vals[0].Str))
		if len(toStr) > len(fromStr) {
			count := int64(strings.Count(vals[0].Str, fromStr))
			need += count * int64(len(toStr)-len(fromStr))
		}
		if err := ev.reserveScratch(need); err != nil {
			return rtVal{}, err
		}
		return rtString(strings.ReplaceAll(vals[0].Str, fromStr, toStr)), nil

	case "length":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: length")
		}
		switch vals[0].Kind {
		case rtValString:
			return rtInt(int64(len(vals[0].Str))), nil
		case rtValList:
			return rtInt(int64(len(vals[0].List))), nil
		default:
			return rtVal{}, ev.errf("string-required: length")
		}

	case "string-append", "concat":
		var total int64
		for _, v := range vals {
			if v.Kind != rtValString {
				return rtVal{}, ev.errf("string-required: %s", op)
			}
			total += int64(len(v.Str))
		}
		if err := ev.reserveScratch(total); err != nil {
			return rtVal{}, err
		}
		var b strings.Builder
		if total > 0 {
			b.Grow(int(total))
		}
		for _, v := range vals {
			b.WriteString(v.Str)
		}
		return rtString(b.String()), nil

	case "string->regexp":
		if len(vals) < 1 || len(vals) > 2 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: string->regexp")
		}
		if vals[0].Kind != rtValString {
			return rtVal{}, ev.errf("string-required: string->regexp")
		}
		fold := false
		if len(vals) == 2 {
			fold = vals[1].truthy()
		}
		rx, err := ev.compileRegex(vals[0].Str, fold)
		if err != nil {
			return rtVal{}, err
		}
		return rtVal{Kind: rtValRegex, Regex: rx, RegexPat: vals[0].Str, RegexFold: fold}, nil

	case "regexp-quote":
		if len(vals) != 1 {
			return rtVal{}, ev.errf("wrong-number-of-arguments: regexp-quote")
		}
		if vals[0].Kind != rtValString {
			return rtVal{}, ev.errf("string-required: regexp-quote")
		}
		if err := ev.reserveScratch(int64(len(vals[0].Str))*2 + 8); err != nil {
			return rtVal{}, err
		}
		return rtString(quotePOSIXERE(vals[0].Str)), nil
	}
	return rtVal{}, ev.errf("unbound operator: %s", op)
}

func (ev *rtEvaluator) compareValues(a, b rtVal) (rtVal, error) {
	if a.Kind != b.Kind {
		if a.Kind == rtValString || b.Kind == rtValString {
			return rtVal{}, ev.errf("string-required: <>")
		}
		if a.Kind == rtValInt || b.Kind == rtValInt {
			return rtVal{}, ev.errf("integer-required: <>")
		}
		return rtVal{}, ev.errf("wrong-type-argument: <>")
	}
	switch a.Kind {
	case rtValInt:
		switch {
		case a.Int < b.Int:
			return rtInt(-1), nil
		case a.Int > b.Int:
			return rtInt(1), nil
		default:
			return rtInt(0), nil
		}
	case rtValString:
		return rtInt(int64(strings.Compare(a.Str, b.Str))), nil
	case rtValBool:
		switch {
		case !a.Bool && b.Bool:
			return rtInt(-1), nil
		case a.Bool && !b.Bool:
			return rtInt(1), nil
		default:
			return rtInt(0), nil
		}
	case rtValList:
		n := min(len(a.List), len(b.List))
		for i := 0; i < n; i++ {
			c, err := ev.compareValues(a.List[i], b.List[i])
			if err != nil {
				return rtVal{}, err
			}
			if c.Int != 0 {
				return c, nil
			}
		}
		switch {
		case len(a.List) < len(b.List):
			return rtInt(-1), nil
		case len(a.List) > len(b.List):
			return rtInt(1), nil
		default:
			return rtInt(0), nil
		}
	default:
		return rtVal{}, ev.errf("wrong-type-argument: <>")
	}
}

func (ev *rtEvaluator) applyRegex(rxVal rtVal, args []*rtExpr, left *tagEntry, right *tagEntry) (rtVal, error) {
	if len(args) < 1 || len(args) > 3 {
		return rtVal{}, ev.errf("wrong-number-of-arguments: regexp")
	}
	target, err := ev.eval(args[0], left, right)
	if err != nil {
		return rtVal{}, err
	}
	if len(args) == 1 {
		if target.Kind == rtValBool && !target.Bool {
			return rtBool(false), nil
		}
		if target.Kind != rtValString {
			return rtVal{}, ev.errf("string-required: regexp")
		}
		groups, err := rxVal.Regex.Find(ev.ctx, []byte(target.Str), 0)
		if err != nil {
			return rtVal{}, err
		}
		return rtBool(groups != nil), nil
	}

	groupVal, err := ev.eval(args[1], left, right)
	if err != nil {
		return rtVal{}, err
	}
	if groupVal.Kind != rtValInt || groupVal.Int < 0 {
		return rtVal{}, ev.errf("integer-required: regexp")
	}

	defaultVal := rtString("")
	if len(args) == 3 {
		defaultVal, err = ev.eval(args[2], left, right)
		if err != nil {
			return rtVal{}, err
		}
	}

	if target.Kind == rtValBool && !target.Bool {
		return defaultVal, nil
	}
	if target.Kind != rtValString {
		return rtVal{}, ev.errf("string-required: regexp")
	}

	groups, err := rxVal.Regex.Find(ev.ctx, []byte(target.Str), 0)
	if err != nil {
		return rtVal{}, err
	}
	if groups == nil {
		return defaultVal, nil
	}
	idx := int(groupVal.Int) * 2
	if idx+1 >= len(groups) || groups[idx] < 0 || groups[idx+1] < 0 {
		return defaultVal, nil
	}
	return rtString(target.Str[groups[idx]:groups[idx+1]]), nil
}

func quotePOSIXERE(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '.', '^', '$', '*', '+', '?', '(', ')', '[', ']', '{', '}', '|':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// measureFormatterVal computes the exact rendered byte length of v before any
// output buffer allocation.
func measureFormatterVal(v rtVal) (int64, error) {
	switch v.Kind {
	case rtValBool:
		if v.Bool {
			return 1, nil
		}
		return 0, nil
	case rtValInt:
		var scratch [24]byte
		return int64(len(strconv.AppendInt(scratch[:0], v.Int, 10))), nil
	case rtValString:
		return int64(len(v.Str)), nil
	case rtValList:
		var total int64
		for i, item := range v.List {
			if v.CommaJoined && i > 0 {
				total++
			}
			n, err := measureFormatterVal(item)
			if err != nil {
				return 0, err
			}
			total += n
		}
		return total, nil
	default:
		return 0, errors.New("unsupported formatter value")
	}
}

// renderFormatterValMetered reserves exact output bytes in ledger BEFORE
// allocating the formatter builder, returning the rendered string and a release
// callback that frees the reservation after emission or on error.
func renderFormatterValMetered(ledger *rtMemoryLedger, v rtVal) (string, func(), error) {
	need, err := measureFormatterVal(v)
	if err != nil {
		return "", func() {}, err
	}
	release := func() {}
	if ledger != nil && need > 0 {
		rel, memErr := ledger.reserve(need)
		if memErr != nil {
			return "", func() {}, memErr
		}
		release = rel
	}
	var b strings.Builder
	if need > 0 {
		b.Grow(int(need))
	}
	if err := writeFormatterVal(&b, v); err != nil {
		release()
		return "", func() {}, err
	}
	return b.String(), release, nil
}

func writeFormatterVal(b *strings.Builder, v rtVal) error {
	switch v.Kind {
	case rtValBool:
		if v.Bool {
			b.WriteByte('\n')
		}
		return nil
	case rtValInt:
		b.WriteString(strconv.FormatInt(v.Int, 10))
		return nil
	case rtValString:
		b.WriteString(v.Str)
		return nil
	case rtValList:
		for i, item := range v.List {
			if v.CommaJoined && i > 0 {
				b.WriteByte(',')
			}
			if err := writeFormatterVal(b, item); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("unsupported formatter value")
	}
}
