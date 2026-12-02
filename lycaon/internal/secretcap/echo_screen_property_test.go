package secretcap

import (
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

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
	_, s := echoFixture()
	for _, body := range []string{plainEcho + punctEcho, "hello\n", base64.RawStdEncoding.EncodeToString([]byte("admin:" + plainEcho + "x"))} {
		f.Add(body, []byte{3, 6})
	}
	f.Fuzz(func(t *testing.T, body string, cuts []byte) {
		whole := readEcho(t, s, strings.NewReader(body))
		if outputHoldsEcho(whole, plainEcho) || outputHoldsEcho(whole, punctEcho) {
			t.Fatal("screened body retains a canary")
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
		if readEcho(t, s, io.MultiReader(sources...)) != whole {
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
				if err == io.EOF {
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
