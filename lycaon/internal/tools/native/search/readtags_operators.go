package search

import (
	"fmt"
	"strconv"
	"strings"
)

// rtRefusal names why an operator does not take its arguments.
type rtRefusal string

const (
	rtWrongType        rtRefusal = "wrong-type-argument"
	rtNumberRequired   rtRefusal = "number-required"
	rtIntegerRequired  rtRefusal = "integer-required"
	rtStringRequired   rtRefusal = "string-required"
	rtBooleanRequired  rtRefusal = "boolean-required"
	rtWrongLength      rtRefusal = "unexpected-string-length"
	rtIntegerOverflows rtRefusal = "integer-out-of-range"
)

func (r rtRefusal) Error() string { return string(r) }

// rtOperator implements one catalog term. Exactly one of its functions is set:
// form evaluates its own arguments, apply takes their values, and tag also
// reads the tag the term's $ or & selects.
type rtOperator struct {
	min   int
	form  func(ev *rtEvaluator, args []*rtExpr) (rtVal, error)
	apply func(ev *rtEvaluator, values []rtVal) (rtVal, error)
	tag   func(entry *tagEntry, values []rtVal) (rtVal, error)
}

// rtOperators implements every term the readtags catalog entry declares. The
// catalog says which kind of expression has a term and what help says of it.
// The & terms are the $ terms read from the second tag.
var rtOperators = map[string]rtOperator{
	"and":    {form: evalRTAnd},
	"or":     {form: evalRTOr},
	"if":     {min: 3, form: evalRTIf},
	"cond":   {form: evalRTCond},
	"begin":  {min: 1, form: evalRTBegin},
	"begin0": {min: 1, form: evalRTBegin0},
	"<or>":   {min: 1, form: evalRTFirstOrder},
	"printX": {min: 1, form: func(ev *rtEvaluator, args []*rtExpr) (rtVal, error) { return ev.eval(args[0]) }},

	"true":  rtConstant(rtBool(true)),
	"false": rtConstant(rtBool(false)),
	"nil":   rtConstant(rtList(nil)),
	"list": {apply: func(ev *rtEvaluator, values []rtVal) (rtVal, error) {
		return rtList(values), ev.reserveScratch(int64(len(values)) * rtValueBytes)
	}},
	"print": {min: 1, apply: func(ev *rtEvaluator, values []rtVal) (rtVal, error) {
		_, err := fmt.Fprintln(ev.stderr, values[0])
		return values[0], err
	}},

	"not":     rtPure(1, func(v []rtVal) (rtVal, error) { return rtBool(!v[0].truthy()), nil }),
	"null?":   rtPure(1, func(v []rtVal) (rtVal, error) { return rtBool(v[0].emptyList()), nil }),
	"eq?":     rtPure(2, func(v []rtVal) (rtVal, error) { return rtBool(v[0].equal(v[1])), nil }),
	"<":       rtComparison(func(a, b int64) bool { return a < b }),
	">":       rtComparison(func(a, b int64) bool { return a > b }),
	"<=":      rtComparison(func(a, b int64) bool { return a <= b }),
	">=":      rtComparison(func(a, b int64) bool { return a >= b }),
	"+":       rtArithmetic(func(a, b int64) (int64, bool) { return a + b, (a+b > a) == (b > 0) }),
	"-":       rtArithmetic(func(a, b int64) (int64, bool) { return a - b, (a-b < a) == (b > 0) }),
	"<>":      rtPure(2, orderRTValues),
	"*-":      rtPure(1, reverseRTOrder),
	"member":  rtPure(2, findRTMember),
	"length":  rtPure(1, measureRTString),
	"prefix?": rtStringTest(strings.HasPrefix),
	"suffix?": rtStringTest(strings.HasSuffix),
	"substr?": rtStringTest(strings.Contains),

	"downcase":       rtCase('A', 'Z', 'a'-'A'),
	"upcase":         rtCase('a', 'z', 'A'-'a'),
	"tr":             {min: 2, apply: replaceRTByte},
	"concat":         {apply: joinRTStrings},
	"string-append":  {apply: joinRTStrings},
	"string->regexp": {min: 1, form: buildRTRegex},
	"regexp-quote":   {min: 1, apply: quoteRTRegex},

	"$": {min: 1, tag: lookupRTField},

	"$name":    rtTagText(func(e *tagEntry) string { return e.Name }),
	"$input":   rtTagText(func(e *tagEntry) string { return e.File }),
	"$pattern": rtTagText(func(e *tagEntry) string { return e.Address }),
	"$kind":    rtTagText(func(e *tagEntry) string { return e.Kind }),
	"$line": rtTagValue(func(e *tagEntry) rtVal {
		if e.Line <= 0 {
			return rtBool(false)
		}
		return rtInt(e.Line)
	}),
	"$file":           rtTagValue(func(e *tagEntry) rtVal { return rtBool(e.FileScope) }),
	"$end":            rtNumberField("end"),
	"$nth":            rtNumberField("nth"),
	"$access":         rtTextField("access"),
	"$extras":         rtTextField("extras"),
	"$implementation": rtTextField("implementation"),
	"$inherits":       rtTextField("inherits"),
	"$language":       rtTextField("language"),
	"$roles":          rtTextField("roles"),
	"$signature":      rtTextField("signature"),
	"$xpath":          rtTextField("xpath"),
	"$scope":          rtTextField("scope"),
	"$scope-kind":     rtKindField("scope"),
	"$scope-name":     rtNameField("scope"),
	"$typeref":        rtTextField("typeref"),
	"$typeref-kind":   rtKindField("typeref"),
	"$typeref-name":   rtNameField("typeref"),
}

// rtValueBytes is the working memory charged for one list item.
const rtValueBytes = 32

func rtConstant(value rtVal) rtOperator {
	return rtPure(0, func([]rtVal) (rtVal, error) { return value, nil })
}

func rtPure(least int, apply func([]rtVal) (rtVal, error)) rtOperator {
	return rtOperator{min: least, apply: func(_ *rtEvaluator, values []rtVal) (rtVal, error) { return apply(values) }}
}

func rtTagValue(read func(*tagEntry) rtVal) rtOperator {
	return rtOperator{tag: func(entry *tagEntry, _ []rtVal) (rtVal, error) { return read(entry), nil }}
}

func rtTagText(read func(*tagEntry) string) rtOperator {
	return rtTagValue(func(entry *tagEntry) rtVal {
		if text := read(entry); text != "" {
			return rtString(text)
		}
		return rtBool(false)
	})
}

// rtFieldValue reads an extension field. A tag without it has #f; an empty
// field is empty text.
func rtFieldValue(name string, convert func(string) rtVal) rtOperator {
	return rtTagValue(func(entry *tagEntry) rtVal {
		if text, ok := tagEntryField(*entry, name); ok {
			return convert(text)
		}
		return rtBool(false)
	})
}

func rtTextField(name string) rtOperator { return rtFieldValue(name, rtString) }

func rtNumberField(name string) rtOperator {
	return rtFieldValue(name, func(text string) rtVal {
		number, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return rtBool(false)
		}
		return rtInt(number)
	})
}

func rtKindField(name string) rtOperator {
	return rtFieldValue(name, func(text string) rtVal {
		kind, _, ok := strings.Cut(text, ":")
		if !ok {
			return rtBool(false)
		}
		return rtString(kind)
	})
}

func rtNameField(name string) rtOperator {
	return rtFieldValue(name, func(text string) rtVal {
		_, rest, ok := strings.Cut(text, ":")
		if !ok {
			return rtBool(false)
		}
		return rtString(rest)
	})
}

func lookupRTField(entry *tagEntry, values []rtVal) (rtVal, error) {
	if values[0].Kind != rtValString {
		return rtVal{}, rtWrongType
	}
	if text, ok := tagEntryField(*entry, values[0].Str); ok {
		return rtString(text), nil
	}
	if len(values) > 1 {
		return values[1], nil
	}
	return rtBool(false), nil
}

func evalRTAnd(ev *rtEvaluator, args []*rtExpr) (rtVal, error) {
	value := rtBool(true)
	for _, arg := range args {
		var err error
		if value, err = ev.eval(arg); err != nil || !value.truthy() {
			return value, err
		}
	}
	return value, nil
}

func evalRTOr(ev *rtEvaluator, args []*rtExpr) (rtVal, error) {
	for _, arg := range args {
		if value, err := ev.eval(arg); err != nil || value.truthy() {
			return value, err
		}
	}
	return rtBool(false), nil
}

func evalRTIf(ev *rtEvaluator, args []*rtExpr) (rtVal, error) {
	test, err := ev.eval(args[0])
	if err != nil {
		return rtVal{}, err
	}
	if test.truthy() {
		return ev.eval(args[1])
	}
	return ev.eval(args[2])
}

func evalRTCond(ev *rtEvaluator, args []*rtExpr) (rtVal, error) {
	for _, clause := range args {
		if clause.Kind != rtExprList || len(clause.List) == 0 {
			return rtVal{}, ev.errf("%s: %s", string(rtWrongType), formatRTExpr(clause))
		}
		test, err := ev.eval(clause.List[0])
		if err != nil {
			return rtVal{}, err
		}
		if !test.truthy() {
			continue
		}
		if len(clause.List) == 1 {
			return test, nil
		}
		return evalRTBegin(ev, clause.List[1:])
	}
	return rtBool(false), nil
}

func evalRTBegin(ev *rtEvaluator, args []*rtExpr) (value rtVal, err error) {
	for _, arg := range args {
		if value, err = ev.eval(arg); err != nil {
			return rtVal{}, err
		}
	}
	return value, nil
}

func evalRTBegin0(ev *rtEvaluator, args []*rtExpr) (rtVal, error) {
	value, err := ev.eval(args[0])
	if err != nil {
		return rtVal{}, err
	}
	_, err = evalRTBegin(ev, args[1:])
	return value, err
}

// evalRTFirstOrder gives the first value that puts one tag before the other.
// Only 1 and -1 do, which is what <> and *- give; without one it is the last.
func evalRTFirstOrder(ev *rtEvaluator, args []*rtExpr) (value rtVal, err error) {
	for _, arg := range args {
		if value, err = ev.eval(arg); err != nil {
			return rtVal{}, err
		}
		if value.Kind == rtValInt && (value.Int == 1 || value.Int == -1) {
			return value, nil
		}
	}
	return value, nil
}

func rtComparison(holds func(a, b int64) bool) rtOperator {
	return rtPure(2, func(v []rtVal) (rtVal, error) {
		if v[0].Kind != rtValInt || v[1].Kind != rtValInt {
			return rtVal{}, rtNumberRequired
		}
		return rtBool(holds(v[0].Int, v[1].Int)), nil
	})
}

func rtArithmetic(compute func(a, b int64) (int64, bool)) rtOperator {
	return rtPure(2, func(v []rtVal) (rtVal, error) {
		if v[0].Kind != rtValInt || v[1].Kind != rtValInt {
			return rtVal{}, rtIntegerRequired
		}
		result, exact := compute(v[0].Int, v[1].Int)
		if !exact {
			return rtVal{}, rtIntegerOverflows
		}
		return rtInt(result), nil
	})
}

func orderRTValues(v []rtVal) (rtVal, error) {
	a, b := v[0], v[1]
	switch a.Kind {
	case rtValString:
		if b.Kind != rtValString {
			return rtVal{}, rtStringRequired
		}
		return rtInt(int64(strings.Compare(a.Str, b.Str))), nil
	case rtValInt:
		if b.Kind != rtValInt {
			return rtVal{}, rtNumberRequired
		}
		switch {
		case a.Int < b.Int:
			return rtInt(-1), nil
		case a.Int > b.Int:
			return rtInt(1), nil
		}
		return rtInt(0), nil
	case rtValBool:
		if b.Kind != rtValBool {
			return rtVal{}, rtBooleanRequired
		}
		return rtInt(0), nil
	default:
		return rtVal{}, rtWrongType
	}
}

func reverseRTOrder(v []rtVal) (rtVal, error) {
	switch {
	case v[0].Kind != rtValInt:
		return rtVal{}, rtIntegerRequired
	case v[0].Int > 0:
		return rtInt(-1), nil
	case v[0].Int < 0:
		return rtInt(1), nil
	}
	return rtInt(0), nil
}

func findRTMember(v []rtVal) (rtVal, error) {
	if v[1].Kind != rtValList {
		return rtVal{}, rtWrongType
	}
	for i, item := range v[1].List {
		if v[0].equal(item) {
			return rtList(v[1].List[i:]), nil
		}
	}
	return rtBool(false), nil
}

func measureRTString(v []rtVal) (rtVal, error) {
	if v[0].Kind != rtValString {
		return rtVal{}, rtWrongType
	}
	return rtInt(int64(len(v[0].Str))), nil
}

func rtStringTest(holds func(text, part string) bool) rtOperator {
	return rtPure(2, func(v []rtVal) (rtVal, error) {
		if v[0].Kind != rtValString || v[1].Kind != rtValString {
			return rtVal{}, rtWrongType
		}
		return rtBool(holds(v[0].Str, v[1].Str)), nil
	})
}

// rtCase shifts the ASCII letters low to high, in a text or in the texts of a
// list. Any other value stays as it is.
func rtCase(low, high byte, shift int) rtOperator {
	shiftText := func(ev *rtEvaluator, value rtVal) (rtVal, error) {
		if value.Kind != rtValString {
			return value, nil
		}
		if err := ev.reserveScratch(int64(len(value.Str))); err != nil {
			return rtVal{}, err
		}
		out := []byte(value.Str)
		for i, c := range out {
			if c >= low && c <= high {
				out[i] = byte(int(c) + shift)
			}
		}
		return rtString(string(out)), nil
	}
	return rtOperator{min: 1, apply: func(ev *rtEvaluator, v []rtVal) (rtVal, error) {
		if v[0].Kind != rtValList {
			return shiftText(ev, v[0])
		}
		if err := ev.reserveScratch(int64(len(v[0].List)) * rtValueBytes); err != nil {
			return rtVal{}, err
		}
		items := make([]rtVal, len(v[0].List))
		for i, item := range v[0].List {
			var err error
			if items[i], err = shiftText(ev, item); err != nil {
				return rtVal{}, err
			}
		}
		return rtList(items), nil
	}}
}

func replaceRTByte(ev *rtEvaluator, v []rtVal) (rtVal, error) {
	if v[0].Kind != rtValString {
		return v[0], nil
	}
	if v[1].Kind != rtValString {
		return rtVal{}, rtStringRequired
	}
	if len(v[1].Str) != 2 {
		return rtVal{}, rtWrongLength
	}
	if err := ev.reserveScratch(int64(len(v[0].Str))); err != nil {
		return rtVal{}, err
	}
	out := []byte(v[0].Str)
	for i, c := range out {
		if c == v[1].Str[0] {
			out[i] = v[1].Str[1]
		}
	}
	return rtString(string(out)), nil
}

func joinRTStrings(ev *rtEvaluator, values []rtVal) (rtVal, error) {
	var total int64
	for _, value := range values {
		if value.Kind != rtValString {
			return rtVal{}, ev.errf("%s: %s", string(rtStringRequired), value)
		}
		total += int64(len(value.Str))
	}
	if err := ev.reserveScratch(total); err != nil {
		return rtVal{}, err
	}
	var out strings.Builder
	out.Grow(int(total))
	for _, value := range values {
		out.WriteString(value.Str)
	}
	return rtString(out.String()), nil
}

// buildRTRegex takes the text of a pattern and, after :case-fold, whether it
// ignores case.
func buildRTRegex(ev *rtEvaluator, args []*rtExpr) (rtVal, error) {
	fold := false
	if len(args) > 1 {
		if len(args) != 3 || args[1].Kind != rtExprSymbol || args[1].Str != ":case-fold" {
			return rtVal{}, ev.errf("%s: string->regexp", string(rtWrongType))
		}
		value, err := ev.eval(args[2])
		if err != nil {
			return rtVal{}, err
		}
		fold = value.truthy()
	}
	pattern, err := ev.eval(args[0])
	if err != nil {
		return rtVal{}, err
	}
	if pattern.Kind != rtValString {
		return rtVal{}, ev.errf("%s: string->regexp", string(rtStringRequired))
	}
	return ev.regex(pattern.Str, fold)
}

func quoteRTRegex(ev *rtEvaluator, values []rtVal) (rtVal, error) {
	if values[0].Kind != rtValString {
		return rtVal{}, rtStringRequired
	}
	text := values[0].Str
	if err := ev.reserveScratch(int64(len(text)) * 2); err != nil {
		return rtVal{}, err
	}
	var out strings.Builder
	out.Grow(len(text) * 2)
	for i := range len(text) {
		if strings.IndexByte(`\.^$*+?()[]{}|`, text[i]) >= 0 {
			out.WriteByte('\\')
		}
		out.WriteByte(text[i])
	}
	return rtString(out.String()), nil
}
