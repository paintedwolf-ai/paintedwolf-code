package textutil

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

// runXargs reads literal items incrementally and dispatches bounded batches.
func runXargs(inv *invocation) error {
	x := xargsRun{inv: inv}
	plan, err := x.plan()
	if err != nil {
		return err
	}
	input, err := x.input(plan)
	if err != nil {
		return err
	}
	return x.execute(input, plan)
}

// xargsRun is one xargs invocation's input splitting and batch planning.
type xargsRun struct{ inv *invocation }

// xargsPlan is what the options select, the last one winning where several
// decide the same thing: how input is read, count items or lines per batch (0
// fills by size), one line per batch with replacing (-I, GNU -i), BSD -J's
// argument that the items replace, the byte cap of a command line (-s, 0 for
// none) and whether exceeding it refuses instead of starting another batch
// (-x), and parallel batches at once.
type xargsPlan struct {
	syntax                 xargsSyntax
	count, lines, parallel int
	placeholder            commandprogram.Field
	replacing              bool
	join                   string
	maxChars               int64
	exact                  bool
}

func (x xargsRun) plan() (xargsPlan, error) {
	plan := xargsPlan{parallel: 1}
	delimiter := ""
	for _, item := range x.inv.argv.Items {
		if item.Option == nil {
			continue
		}
		option := *item.Option
		var value commandprogram.Field
		if len(option.Values) > 0 {
			value = option.Values[0]
		}
		var err error
		switch option.Key {
		case "-0":
			delimiter = "\x00"
		case "-d":
			delimiter, err = x.delimiter(value)
		case "-E", "-e":
			plan.syntax.marker = value.Value
		case "-n":
			plan.count, err = x.count(value)
		case "-L":
			plan.lines, err = x.count(value)
		case "-l":
			plan.lines = 1
			if len(option.Values) > 0 {
				plan.lines, err = x.count(value)
			}
		case "-I", "-i":
			if len(option.Values) == 0 {
				value = commandprogram.Field{Value: "{}", Span: option.Span}
			}
			if value.Value == "" {
				err = x.inv.usage(value, "a nonempty placeholder")
			}
			plan.placeholder, plan.replacing = value, true
		case "-J":
			if value.Value == "" {
				err = x.inv.usage(value, "a nonempty -J placeholder")
			}
			plan.join = value.Value
		case "-s":
			var size int
			size, err = x.count(value)
			plan.maxChars = int64(size)
		case "-x":
			plan.exact = true
		case "-P":
			plan.parallel, err = x.parallel(value)
		}
		if err != nil {
			return plan, err
		}
	}
	switch {
	case plan.count > 0 && plan.lines > 0:
		return plan, x.inv.usage(x.inv.commandWord(), "-n or -L, not both")
	case plan.replacing && (plan.count > 1 || plan.lines > 0 || plan.join != ""):
		return plan, x.inv.usage(plan.placeholder, "-I alone, without -L, -J or more than one item per batch")
	}
	// A batch of whole lines is never split, nor under -x one of -n items.
	plan.exact = plan.lines > 0 || plan.exact && plan.count > 0
	switch {
	case delimiter != "":
		plan.syntax.ends = delimiter
	case plan.replacing:
		plan.syntax.ends, plan.syntax.quoting = "\n", true
	default:
		plan.syntax.ends, plan.syntax.quoting = " \t\n", true
	}
	return plan, nil
}

// parallel is -P's process count within the host's bound, which 0 selects.
func (x xargsRun) parallel(value commandprogram.Field) (int, error) {
	n, err := strconv.Atoi(value.Value)
	if err != nil || n < 0 || strings.HasPrefix(value.Value, "+") {
		return 0, x.inv.usage(value, "a process count from 0")
	}
	bound := int(x.inv.limit("concurrent_processes"))
	if n == 0 || n > bound {
		n = bound
	}
	return max(n, 1), nil
}

func (x xargsRun) count(value commandprogram.Field) (int, error) {
	count, err := strconv.Atoi(value.Value)
	if err != nil || count < 1 || strings.HasPrefix(value.Value, "+") {
		return 0, x.inv.usage(value, "a positive COUNT")
	}
	return count, nil
}

// delimiter reads -d's one byte or C escape (\n, \t, \0, \\, \NNN octal, \xHH).
func (x xargsRun) delimiter(value commandprogram.Field) (string, error) {
	text := value.Value
	switch {
	case len(text) == 1:
		return text, nil
	case text == `\0`:
		return "\x00", nil
	case strings.HasPrefix(text, `\`) && len(text) >= 2:
		if c, width, _ := trByte(text); width == len(text) {
			return string([]byte{c}), nil
		}
		if text[1] == 'x' && len(text) <= 4 {
			if v, err := strconv.ParseUint(text[2:], 16, 8); err == nil {
				return string([]byte{byte(v)}), nil
			}
		}
	}
	return "", x.inv.usage(value, "one delimiter byte or a C escape")
}
