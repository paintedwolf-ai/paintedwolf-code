package search

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCommonGlobLiteralUTF8Boundaries(t *testing.T) {
	t.Parallel()

	// Ω (0xCE 0xA9) and © (0xC2 0xA9) share trailing byte 0xA9 before "go".
	// Byte-wise slicing would return invalid UTF-8 "\xa9go", which SQLite instr
	// over text does not match against either filename.
	got := commonGlobLiteral([]string{"*Ωgo", "*©go"})
	if got != "go" {
		t.Fatalf("commonGlobLiteral([*Ωgo, *©go]) = %q (%x), want %q", got, []byte(got), "go")
	}
	if !utf8.ValidString(got) {
		t.Fatalf("commonGlobLiteral returned invalid UTF-8: %x", []byte(got))
	}

	// Property test over random multi-byte UTF-8 patterns.
	alphabet := []rune{'Ω', '©', 'é', 'ü', 'α', 'β', '中', '文', '🚀', 'a', 'b', 'g', 'o', '_', '.'}
	rng := rand.New(rand.NewPCG(42, 99))
	for trial := range 200 {
		sharedLen := 1 + rng.IntN(4)
		var shared strings.Builder
		for range sharedLen {
			shared.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		n := 2 + rng.IntN(3)
		patterns := make([]string, n)
		names := make([]string, n)
		for i := range n {
			var pre, suf strings.Builder
			for range 1 + rng.IntN(3) {
				pre.WriteRune(alphabet[rng.IntN(len(alphabet))])
			}
			for range rng.IntN(3) {
				suf.WriteRune(alphabet[rng.IntN(len(alphabet))])
			}
			name := pre.String() + shared.String() + suf.String()
			names[i] = name
			patterns[i] = "*" + name
		}
		lit := commonGlobLiteral(patterns)
		if !utf8.ValidString(lit) {
			t.Fatalf("trial %d: commonGlobLiteral(%q) returned invalid UTF-8 %x", trial, patterns, []byte(lit))
		}
		if lit != "" {
			for _, name := range names {
				if !strings.Contains(name, lit) {
					t.Fatalf("trial %d: literal %q not contained in %q (patterns=%q)", trial, lit, name, patterns)
				}
			}
		}
	}
}

func TestIndexedGlobAlternativesPreserveMultibyteNames(t *testing.T) {
	// Each pair shares a continuation byte before a varying suffix.
	rng := rand.New(rand.NewPCG(13, 79))
	files := map[string]string{"noise.go": ""}
	var pairs [][2]string
	alphabet := []rune{'中', '文', '🚀', 'α', 'β', 'a'}
	for n := range 16 {
		suffix := fmt.Sprintf("%c%02d.go", alphabet[rng.IntN(len(alphabet))], n)
		pair := [2]string{"Ω" + suffix, "©" + suffix}
		files["left"+pair[0]] = ""
		files["right"+pair[1]] = ""
		pairs = append(pairs, pair)
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)
	metrics := installDiscoveryMetricsCapture(t)
	for _, pair := range pairs {
		live, _ := assertParity(t, h, cat, "glob alternatives", "rg", "--files", "-g", "*"+pair[0], "-g", "*"+pair[1])
		live.expect(t, "glob alternatives", "left"+pair[0]+"\nright"+pair[1]+"\n", "", 0)
		if plans, _, _, _ := metrics.snapshotAndReset(); plans == 0 {
			t.Fatalf("no indexed search for %q", pair)
		}
	}
}
