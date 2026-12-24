package textutil

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
)

// pad emits arbitrary text widths in bounded chunks and stops on the first
// downstream error. Width never becomes an allocation size.
func pad(out io.Writer, d directive, text string) error {
	if d.precision != "" {
		if limit, _ := nativeutility.Digits(d.precision[1:]); limit < len(text) {
			text = text[:limit]
		}
	}
	width, _ := nativeutility.Digits(d.width)
	remaining := max(width-len(text), 0)
	left := strings.Contains(d.flags, "-")
	if left {
		if _, err := io.WriteString(out, text); err != nil {
			return err
		}
	}
	if err := nativeutility.WritePadding(out, ' ', remaining); err != nil {
		return err
	}
	if !left {
		_, err := io.WriteString(out, text)
		return err
	}
	return nil
}

// numericPrecision holds every digit a conversion can compute: a float64 has
// at most 1074 of them after its point and an integer far fewer. Digits a
// format asks for beyond it are zeros.
const numericPrecision = 1100

// numericBytes covers the text of one conversion at numericPrecision.
const numericBytes = 4 * (numericPrecision + 1024)

// writeNumber keeps width and precision out of fmt's allocation: only the
// computed digits are formatted, and the zeros and padding around them are
// written in chunks.
func writeNumber(inv *invocation, out io.Writer, d directive, verb string, value any) error {
	maximum := inv.limit("record_bytes")
	precision, digits := nativeutility.Digits(strings.TrimPrefix(d.precision, "."))
	if int64(precision) > maximum {
		return tools.CommandLimitExceeded("record_bytes", maximum, int64(precision))
	}
	release, err := inv.ports.Memory.Reserve(inv.ctx, numericBytes)
	if err != nil {
		return err
	}
	defer release()
	zeros := max(precision-numericPrecision, 0)
	if digits > 0 {
		d.precision = "." + strconv.Itoa(precision-zeros)
	}
	text := fmt.Sprintf("%"+d.flags+d.precision+verb, value)
	number, _ := value.(float64)
	finite := !math.IsInf(number, 0) && !math.IsNaN(number)
	if !finite {
		text = strings.ToLower(text)
		if !strings.Contains(d.flags, "+") {
			text = strings.TrimPrefix(text, "+")
		}
		if d.verb >= 'A' && d.verb <= 'Z' {
			text = strings.ToUpper(text)
		}
	}
	// Padding zeros follow text[:head], and precision zeros follow text[:tail].
	head, tail := 0, len(text)
	if len(text) > 0 && strings.ContainsRune("+- ", rune(text[0])) {
		head = 1
	}
	if strings.HasPrefix(text[head:], "0x") || strings.HasPrefix(text[head:], "0X") {
		head += 2
	}
	integer := strings.IndexByte("diouxX", d.verb) >= 0
	shortest := strings.IndexByte("gG", d.verb) >= 0 && !strings.Contains(d.flags, "#")
	switch exponent := strings.LastIndexAny(text, "eE"); {
	case integer:
		tail = head
	case !finite || shortest:
		zeros = 0
	case exponent >= 0:
		tail = exponent
	}
	width, _ := nativeutility.Digits(d.width)
	pad := max(width-len(text)-zeros, 0)
	left := strings.Contains(d.flags, "-")
	filled := strings.Contains(d.flags, "0") && !left && finite && (!integer || d.precision == "")
	before, inside, after := pad, 0, 0
	switch {
	case left:
		before, after = 0, pad
	case filled:
		before, inside = 0, pad
	}
	for _, part := range []struct {
		fill  byte
		count int
		text  string
	}{{' ', before, text[:head]}, {'0', inside, text[head:tail]}, {'0', zeros, text[tail:]}, {' ', after, ""}} {
		if err := nativeutility.WritePadding(out, part.fill, part.count); err != nil {
			return err
		}
		if _, err := io.WriteString(out, part.text); err != nil {
			return err
		}
	}
	return nil
}
