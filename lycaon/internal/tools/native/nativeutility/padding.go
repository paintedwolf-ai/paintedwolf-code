package nativeutility

import (
	"io"
	"math"
	"strings"
)

// Digits reads the decimal number text starts with and how many digits it
// has. A number beyond the int range reads as the largest int.
func Digits(text string) (value, width int) {
	for ; width < len(text) && text[width] >= '0' && text[width] <= '9'; width++ {
		digit := int(text[width] - '0')
		if value > (math.MaxInt-digit)/10 {
			value = math.MaxInt
			continue
		}
		value = value*10 + digit
	}
	return value, width
}

// WritePadding writes count copies of fill in bounded chunks and stops on the
// first downstream error, so a width named in a format never becomes an
// allocation size.
func WritePadding(out io.Writer, fill byte, count int) error {
	if count <= 0 {
		return nil
	}
	chunk := strings.Repeat(string(rune(fill)), min(count, outputChunkBytes))
	for count > 0 {
		n := min(count, len(chunk))
		if _, err := io.WriteString(out, chunk[:n]); err != nil {
			return err
		}
		count -= n
	}
	return nil
}
