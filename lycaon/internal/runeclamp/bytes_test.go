package runeclamp

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFitBytesProperties(t *testing.T) {
	t.Parallel()
	alphabet := []rune{
		'a', 'z', '0', ' ', '\n',
		'é', 'ñ', 'ü', // 2-byte UTF-8
		'中', '日', '…', '—', // 3-byte UTF-8
		'😀', '🐺', '🧪', // 4-byte UTF-8
	}
	markers := []string{
		Marker,
		TruncatedSuffix,
		"…(truncated)\n",
		"...",
		"",
	}
	rng := rand.New(rand.NewSource(20261229))

	samples := []string{
		"",
		"a",
		"é",
		"中",
		"🐺",
		"abcdef",
		"héllo wörld 🐺✨",
		strings.Repeat("🐺", 20),
		strings.Repeat("a中", 30),
	}
	for range 80 {
		n := rng.Intn(64)
		var b strings.Builder
		for range n {
			b.WriteRune(alphabet[rng.Intn(len(alphabet))])
		}
		samples = append(samples, b.String())
	}

	assertFit := func(name, s string, maxBytes int, mark string, mode fitMode, got string) {
		t.Helper()
		wantMax := max(maxBytes, 0)
		if len(got) > wantMax {
			t.Fatalf("%s(%q, %d, mark=%q) len=%d exceeds limit %d: %q", name, s, maxBytes, mark, len(got), wantMax, got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("%s(%q, %d, mark=%q) produced invalid UTF-8: %q", name, s, maxBytes, mark, got)
		}
		if maxBytes <= 0 {
			if got != "" {
				t.Fatalf("%s(%q, %d, mark=%q) = %q, want empty", name, s, maxBytes, mark, got)
			}
			return
		}
		if len(s) <= maxBytes {
			if got != s {
				t.Fatalf("%s(%q, %d, mark=%q) = %q, want unchanged %q", name, s, maxBytes, mark, got, s)
			}
			return
		}
		if len(mark) <= maxBytes {
			switch mode {
			case fitHead:
				if !strings.HasSuffix(got, mark) {
					t.Fatalf("%s(%q, %d, mark=%q) = %q, missing suffix mark", name, s, maxBytes, mark, got)
				}
			case fitTail:
				if !strings.HasPrefix(got, mark) {
					t.Fatalf("%s(%q, %d, mark=%q) = %q, missing prefix mark", name, s, maxBytes, mark, got)
				}
			case fitMiddle:
				if !strings.Contains(got, mark) {
					t.Fatalf("%s(%q, %d, mark=%q) = %q, missing middle mark", name, s, maxBytes, mark, got)
				}
			}
		} else {
			var want string
			if mode == fitTail {
				want = CutBytesTail(s, maxBytes)
			} else {
				want = CutBytes(s, maxBytes)
			}
			if got != want {
				t.Fatalf("%s(%q, %d, mark=%q) = %q, want cut %q when mark does not fit", name, s, maxBytes, mark, got, want)
			}
		}
	}

	for _, s := range samples {
		limits := []int{-3, 0, 1, 2, 3, 4, 5, 12, 15, len(s) - 1, len(s), len(s) + 4}
		for _, maxBytes := range limits {
			assertFit("FitBytes", s, maxBytes, Marker, fitHead, FitBytes(s, maxBytes))
			assertFit("FitBytesTail", s, maxBytes, Marker, fitTail, FitBytesTail(s, maxBytes))
			assertFit("FitBytesMiddle", s, maxBytes, Marker, fitMiddle, FitBytesMiddle(s, maxBytes))
			assertFit("ClampBytesMiddle", s, maxBytes, Marker, fitMiddle, ClampBytesMiddle(s, maxBytes))
			for _, mark := range markers {
				assertFit("FitBytesWithMarker", s, maxBytes, mark, fitHead, FitBytesWithMarker(s, maxBytes, mark))
				assertFit("FitBytesTailWithMarker", s, maxBytes, mark, fitTail, FitBytesTailWithMarker(s, maxBytes, mark))
				assertFit("FitBytesMiddleWithMarker", s, maxBytes, mark, fitMiddle, FitBytesMiddleWithMarker(s, maxBytes, mark))
			}
		}
	}
}
