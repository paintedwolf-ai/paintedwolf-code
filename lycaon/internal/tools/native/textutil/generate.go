package textutil

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math/big"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
)

// runSeq prints FIRST, FIRST+INCREMENT, ... up to LAST in exact decimal
// arithmetic, as GNU seq does: integers print as integers, otherwise every
// number has the precision of the more precise of FIRST and INCREMENT. -w
// pads with leading zeros, -s separates (the final newline is kept), BSD -t
// replaces that final newline, and -f formats each number with one floating
// conversion.
func runSeq(inv *invocation) error {
	operands := inv.operands()
	if len(operands) == 0 || len(operands) > 3 {
		return inv.usage(inv.commandWord(), "LAST, FIRST LAST or FIRST INCREMENT LAST")
	}
	numbers := make([]seqNumber, len(operands))
	for i, operand := range operands {
		// A number, its text and the text of its successors each hold at
		// most these digits.
		if err := inv.reserve(seqNumberCopies * decimalDigits(operand.Value)); err != nil {
			return err
		}
		n, ok := parseDecimal(operand.Value)
		if !ok {
			return inv.usage(operand, "a decimal number")
		}
		numbers[i] = n
	}
	first, step, last := seqNumber{value: big.NewRat(1, 1)}, seqNumber{value: big.NewRat(1, 1)}, numbers[len(numbers)-1]
	if len(numbers) > 1 {
		first = numbers[0]
	}
	if len(numbers) == 3 {
		step = numbers[1]
		if step.value.Sign() == 0 {
			return inv.usage(operands[1], "a nonzero INCREMENT")
		}
	}
	if err := inv.reserve(seqBufferBytes); err != nil {
		return err
	}
	out := bufio.NewWriterSize(inv.out, seqBufferBytes)
	write, release, err := seqFormat(inv, out, first, step, last)
	if err != nil {
		return err
	}
	defer release()
	separator, terminator := "\n", "\n"
	if value, ok := inv.value("-s"); ok {
		separator = value.Value
	}
	if value, ok := inv.value("-t"); ok {
		var decoded bytes.Buffer
		decodeEscapes(&decoded, value.Value, escapeFormat)
		terminator = decoded.String()
	}
	count := 0
	for current := new(big.Rat).Set(first.value); step.value.Sign() > 0 && current.Cmp(last.value) <= 0 || step.value.Sign() < 0 && current.Cmp(last.value) >= 0; current.Add(current, step.value) {
		if count > 0 {
			_, _ = out.WriteString(separator)
		}
		if err := write(current); err != nil {
			return err
		}
		count++
	}
	if count > 0 {
		_, _ = out.WriteString(terminator)
	}
	return out.Flush()
}

const (
	seqBufferBytes = 32 << 10
	// seqNumberCopies covers a number's numerator, denominator, sum and text.
	seqNumberCopies = 8
	// largestExponent is the largest that big.Rat reads.
	largestExponent = 1_000_000
)

// decimalDigits bounds the digits the number in text has when written out.
func decimalDigits(text string) int64 {
	_, exponent, _ := strings.Cut(strings.ToLower(text), "e")
	value, _ := nativeutility.Digits(strings.TrimLeft(exponent, "+-"))
	return int64(len(text) + min(value, largestExponent))
}

type seqNumber struct {
	value     *big.Rat
	precision int
	integer   bool
}

// parseDecimal reads [+-]digits[.digits][e[+-]digits].
func parseDecimal(text string) (seqNumber, bool) {
	body := strings.TrimLeft(text, "+-")
	if len(text)-len(body) > 1 || body == "" {
		return seqNumber{}, false
	}
	mantissa, exponent, hasExponent := strings.Cut(strings.ToLower(body), "e")
	whole, fraction, hasPoint := strings.Cut(mantissa, ".")
	if !allDigits(whole) || !allDigits(fraction) || whole+fraction == "" || (hasExponent && !allDigits(strings.TrimLeft(exponent, "+-"))) || (hasExponent && strings.TrimLeft(exponent, "+-") == "") {
		return seqNumber{}, false
	}
	value, ok := new(big.Rat).SetString(text)
	if !ok {
		return seqNumber{}, false
	}
	n := seqNumber{value: value, integer: !hasPoint && !hasExponent}
	if hasPoint && !hasExponent {
		n.precision = len(fraction)
	}
	return n, true
}

func allDigits(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

// seqFormat writes one number at a time to out; release returns what the
// format holds.
func seqFormat(inv *invocation, out io.Writer, first, step, last seqNumber) (write func(*big.Rat) error, release func(), err error) {
	if value, ok := inv.value("-f"); ok {
		if inv.flag("-w") {
			return nil, nil, inv.usage(value, "-f or -w, not both")
		}
		return seqConversion(inv, out, value)
	}
	precision := max(first.precision, step.precision)
	width := 0
	if inv.flag("-w") {
		width = max(len(first.value.FloatString(precision)), len(last.value.FloatString(precision)))
	}
	return func(v *big.Rat) error {
		text := v.FloatString(precision)
		digits := strings.TrimPrefix(text, "-")
		if _, err := io.WriteString(out, text[:len(text)-len(digits)]); err != nil {
			return err
		}
		if err := nativeutility.WritePadding(out, '0', width-len(text)); err != nil {
			return err
		}
		_, err := io.WriteString(out, digits)
		return err
	}, func() {}, nil
}

// seqConversion is -f: literal text, %% and one floating conversion with
// printf's flags, width and precision. The C locale has no digit grouping, so
// the ' flag changes nothing.
func seqConversion(inv *invocation, out io.Writer, word commandprogram.Field) (func(*big.Rat) error, func(), error) {
	const expected = "a FORMAT with exactly one %e, %f, %g, %E, %F or %G conversion"
	format, release, err := parseFormat(inv.ctx, inv.ports.Memory, withoutGrouping(word.Value))
	var invalid formatError
	if errors.As(err, &invalid) {
		return nil, nil, inv.usage(word, expected)
	}
	if err != nil {
		return nil, nil, err
	}
	conversions := 0
	for _, d := range format {
		if d.verb == 0 {
			continue
		}
		conversions++
		if strings.IndexByte("efgEFG", d.verb) < 0 {
			conversions++
		}
	}
	if conversions != 1 {
		release()
		return nil, nil, inv.usage(word, expected)
	}
	return func(v *big.Rat) error {
		number, _ := v.Float64()
		for _, d := range format {
			if d.verb == 0 {
				if _, err := io.WriteString(out, d.literal); err != nil {
					return err
				}
				continue
			}
			if d.precision == "" {
				d.precision = ".6"
			}
			if err := writeNumber(inv, out, d, string(rune(d.verb)), number); err != nil {
				return err
			}
		}
		return nil
	}, release, nil
}

// withoutGrouping drops the ' flag from each conversion of a format.
func withoutGrouping(format string) string {
	var out strings.Builder
	flags := false
	for i := 0; i < len(format); i++ {
		c := format[i]
		switch {
		case !flags:
			flags = c == '%'
		case c == '\'':
			continue
		default:
			flags = strings.IndexByte("-+ #0", c) >= 0
		}
		out.WriteByte(c)
	}
	return out.String()
}

// runYes repeats its operands (default y) as lines until the consumer closes
// the stream; stream_bytes ends it when nothing does.
func runYes(inv *invocation) error {
	line := "y"
	if operands := inv.operands(); len(operands) > 0 {
		line = strings.Join(operands.Values(), " ")
	}
	chunk := strings.Repeat(line+"\n", max(1, (16<<10)/(len(line)+1)))
	if err := inv.reserve(int64(len(chunk))); err != nil {
		return err
	}
	for {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		if _, err := inv.out.Write([]byte(chunk)); err != nil {
			return err
		}
	}
}

// numericOperands lets seq take negative numbers as GNU seq does: the first
// word that is a number ends its options.
func numericOperands(command string, argv commandprogram.Fields) commandprogram.Fields {
	if command != "seq" {
		return argv
	}
	for i := 1; i < len(argv); i++ {
		word := argv[i].Value
		if word == "--" {
			return argv
		}
		if _, ok := parseDecimal(word); ok {
			out := append(commandprogram.Fields{}, argv[:i]...)
			out = append(out, commandprogram.Field{Value: "--", Span: argv[i].Span})
			return append(out, argv[i:]...)
		}
		switch word {
		case "-s", "-f", "--separator", "--format":
			i++
		}
	}
	return argv
}
