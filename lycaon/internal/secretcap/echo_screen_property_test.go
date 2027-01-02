package secretcap

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var base64Run = regexp.MustCompile(`[A-Za-z0-9+/_-]{8,}={0,2}`)

func decodeBase64Run(run string) ([]byte, bool) {
	raw := strings.TrimRight(run, "=")
	encoding := base64.RawStdEncoding
	if strings.ContainsAny(raw, "-_") {
		encoding = base64.RawURLEncoding
	}
	decoded, err := encoding.DecodeString(raw)
	return decoded, err == nil
}

func outputHoldsEcho(text, value string) bool {
	if strings.Contains(text, value) {
		return true
	}
	for _, form := range secretmatch.EncodedForms(value) {
		if strings.Contains(text, form) {
			return true
		}
	}
	for _, run := range base64Run.FindAllString(text, -1) {
		for offset := 0; offset < 4; offset++ {
			for cut := 0; cut < 4 && len(run)-offset-cut >= 8; cut++ {
				decoded, ok := decodeBase64Run(run[offset : len(run)-cut])
				if ok && bytes.Contains(decoded, []byte(value)) {
					return true
				}
			}
		}
	}
	return false
}

func FuzzEchoScreen(f *testing.F) {
	var s EchoScreen
	for _, set := range differentialValues {
		// All seed sets share the same screen so the fuzzer can combine
		// adjacent spellings and mutate the source partition independently.
		s.Add(&Resolution{values: map[string]resolvedValue{echoID: {value: set.first}, punctID: {value: set.second}}})
		f.Add(set.first+set.second, []byte{1, 4})
	}
	for _, body := range []string{plainEcho + punctEcho, "hello\n", base64.RawStdEncoding.EncodeToString([]byte("admin:" + plainEcho + "x"))} {
		f.Add(body, []byte{3, 6})
	}
	f.Fuzz(func(t *testing.T, body string, cuts []byte) {
		whole := readEcho(t, &s, strings.NewReader(body))
		for _, set := range differentialValues {
			if outputHoldsEcho(whole, set.first) || outputHoldsEcho(whole, set.second) {
				t.Fatal("screened body retains a canary")
			}
		}
		var sources []io.Reader
		for _, cut := range cuts {
			if len(body) == 0 {
				break
			}
			n := min(len(body), 1+int(cut))
			sources = append(sources, strings.NewReader(body[:n]))
			body = body[n:]
		}
		sources = append(sources, strings.NewReader(body))
		if readEcho(t, &s, io.MultiReader(sources...)) != whole {
			t.Fatal("split changed screened bytes")
		}
	})
}

func TestEchoScreenLongRun(t *testing.T) {
	_, s := echoFixture()
	filler := bytes.Repeat([]byte{0xA7, 0x13, 0x5C}, 200000)
	raw := append(append(bytes.Clone(filler), []byte("xx"+plainEcho)...), filler...)
	body := base64.StdEncoding.EncodeToString(raw)
	got := readEcho(t, s, strings.NewReader(body))
	if len(got) != 1600003 || strings.Count(got, executionRedaction) != 1 || outputHoldsEcho(got, plainEcho) {
		t.Fatal("long encoded body differs from the corpus")
	}
	measure := func(src string) float64 {
		reader := strings.NewReader(src)
		var dst [2 * echoChunk]byte
		return testing.AllocsPerRun(2, func() {
			reader.Reset(src)
			r := s.Reader(reader).(*echoReader)
			for {
				_, err := r.Read(dst[:])
				if len(r.buf)-r.at > len(s.exact[0].text)+3 {
					t.Fatal("retained tail exceeds longest spelling plus three")
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("read long stream: %v", err)
				}
			}
		})
	}
	if measure(body) > measure(body[:65536])+1 {
		t.Fatal("allocations grow with body length")
	}
}

func TestEchoScreenEncodedSegments(t *testing.T) {
	// Adjacent standard and URL-safe encodings may each end in a partial
	// quantum. Check decoded output as well as direct spellings.
	raw := make([]byte, 24)
	for i := range raw {
		raw[i] = byte(251 + i%5)
	}
	for size := 4; size <= len(raw); size++ {
		value := string(raw[:size])
		var screen EchoScreen
		screen.Add(&Resolution{values: map[string]resolvedValue{echoID: {value: value}}})
		for offset := 0; offset < 3; offset++ {
			payload := strings.Repeat("x", offset) + value
			for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
				segment := encoding.EncodeToString([]byte(payload))
				for _, suffix := range []string{"--", "//", "_/", "+-"} {
					input := segment + suffix
					out := readEcho(t, &screen, strings.NewReader(input))
					if outputHoldsEcho(out, value) {
						t.Fatalf("encoded segment remained at size %d, alignment %d", size, offset)
					}
				}
			}
		}
	}
}
