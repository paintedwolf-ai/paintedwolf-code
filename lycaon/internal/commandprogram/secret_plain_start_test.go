package commandprogram

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Nothing is lost where the plain start ends, however the text arrives.
func TestThePlainStartEndsAtTheFirstMark(t *testing.T) {
	mark := NewSecretMarks().Mark(secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd"))
	for _, tc := range []struct{ plain, rest string }{
		{"", ""}, {"text {{paintedwolf-marked:", ""}, {"", mark}, {"before {", mark + " after " + mark}, {strings.Repeat("a", 70<<10), mark},
	} {
		for name, slow := range map[string]func(io.Reader) io.Reader{"whole": func(r io.Reader) io.Reader { return r }, "bytes": iotest.OneByteReader, "last with its end": iotest.DataErrReader} {
			start := NewPlainStart(slow(strings.NewReader(tc.plain + tc.rest)))
			plain, err := io.ReadAll(start)
			testutil.FailErr(t, "read the plain start", err)
			rest, err := io.ReadAll(start.Rest())
			testutil.FailErr(t, "read the rest", err)
			if string(plain) != tc.plain || string(rest) != tc.rest || start.Found != (tc.rest != "") {
				t.Errorf("%s: plain %d bytes, rest %d bytes, found %v; want %d and %d", name, len(plain), len(rest), start.Found, len(tc.plain), len(tc.rest))
			}
		}
	}
}
