package search

import (
	"errors"
	"strconv"
	"strings"
)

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
