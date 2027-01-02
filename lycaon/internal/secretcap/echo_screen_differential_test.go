package secretcap

import (
	"bytes"
	"encoding/base64"
	"io"
	"math/rand"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var differentialValues = []struct{ name, first, second string }{
	{"fixture", plainEcho, punctEcho},
	{"prefix", plainEcho, plainEcho + "-and-more"},
	{"suffix", "Value99", plainEcho},
	{"short", "ab12", "Zq9!"},
	{"base64", "QUJDREVGR0g", "dGVzdA=="},
	{"repeated", strings.Repeat("a", 8), strings.Repeat("ab", 4)},
	{"same", plainEcho, plainEcho},
	{"lines", "first-line-of-it\nsecond+line/of it\ndata:", "-----BEGIN KEY-----\nQUJDREVGR0hJSktM\nAQAB\n-----END KEY-----"},
}

// plainScreenOutput performs the original byte-by-byte walk, with the full
// pattern set at every position. It has no candidate index or bulk-copy path.
func plainScreenOutput(s *EchoScreen, body string) string {
	var out strings.Builder
	for at := 0; at < len(body); {
		step := s.match([]byte(body), at, true)
		if step.replacement == "" {
			step.replacement = body[at : at+step.size]
		}
		out.WriteString(step.replacement)
		at += step.size
	}
	return out.String()
}

func differentialPiece(r *rand.Rand, value string) string {
	switch r.Intn(13) {
	case 0:
		return value
	case 1:
		forms := secretmatch.EncodedForms(value)
		return forms[r.Intn(len(forms))]
	case 2:
		return value[:r.Intn(len(value)+1)]
	case 3:
		return value[r.Intn(len(value)+1):]
	case 4, 5:
		prefix := make([]byte, r.Intn(5))
		suffix := make([]byte, r.Intn(5))
		r.Read(prefix)
		r.Read(suffix)
		encoded := append(append(prefix, value...), suffix...)
		encodings := []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}
		return encodings[r.Intn(len(encodings))].EncodeToString(encoded)
	case 6:
		return base64.StdEncoding.EncodeToString([]byte("admin:" + value))
	case 7:
		raw := make([]byte, r.Intn(9))
		r.Read(raw)
		return base64.RawStdEncoding.EncodeToString(raw)
	case 8:
		delimiters := []string{"\n", " ", "=", "==", "\"", "&", "%", "{", ":"}
		return delimiters[r.Intn(len(delimiters))]
	case 9:
		return "data: line\n\n"
	case 10:
		encoded := base64.RawStdEncoding.EncodeToString([]byte("xx" + value + "yy"))
		return encoded[:r.Intn(len(encoded)+1)]
	case 11:
		invalid := []string{"%", "%A", "%zz"}
		return invalid[r.Intn(len(invalid))] + value + invalid[r.Intn(len(invalid))]
	default:
		return string(rune('a' + r.Intn(26)))
	}
}

func TestEchoScreenDifferential(t *testing.T) {
	for i, set := range differentialValues {
		t.Run(set.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(20261202 + int64(i)))
			var screen EchoScreen
			screen.Add(&Resolution{values: map[string]resolvedValue{echoID: {value: set.first}, punctID: {value: set.second}}})
			for sample := range 4000 {
				var b strings.Builder
				for pieces := 1 + rng.Intn(7); pieces > 0; pieces-- {
					values := [2]string{set.first, set.second}
					b.WriteString(differentialPiece(rng, values[rng.Intn(len(values))]))
				}
				body := b.String()
				oracle := plainScreenOutput(&screen, body)
				if readEcho(t, &screen, strings.NewReader(body)) != oracle {
					t.Fatalf("indexed walk differs from plain walk on sample %d", sample)
				}
				if outputHoldsEcho(oracle, set.first) || outputHoldsEcho(oracle, set.second) {
					t.Fatalf("plain walk retains a canary on sample %d", sample)
				}
				for _, src := range []io.Reader{iotest.OneByteReader(strings.NewReader(body)), iotest.HalfReader(strings.NewReader(body))} {
					if readEcho(t, &screen, src) != oracle {
						t.Fatalf("source partition changes sample %d", sample)
					}
				}
				var dst bytes.Buffer
				rd := screen.Reader(strings.NewReader(body))
				buf := make([]byte, 1)
				// Hide the buffer's ReaderFrom so io.CopyBuffer uses buf.
				if _, err := io.CopyBuffer(struct{ io.Writer }{&dst}, rd, buf); err != nil || dst.String() != oracle {
					t.Fatalf("destination partition changes sample %d", sample)
				}
			}
		})
	}
}
