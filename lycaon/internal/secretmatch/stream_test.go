package secretmatch

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/regexp"
)

func TestStreamCatalogMatchesWholePolicy(t *testing.T) {
	value := "fixture_123456abcdef"
	rule := config.Rule{RuleID: "fixture", Description: "Synthetic fixture", Regex: regexp.MustCompile(`(?i)fixture_[a-z0-9]{12}`), Keywords: []string{"fixture"}}
	detector := detect.NewDetector(config.Config{Rules: map[string]config.Rule{"fixture": rule}, Keywords: map[string]struct{}{"fixture": {}}})
	detector.MaxDecodeDepth = 2
	m := &Matcher{detector: detector}
	m.fingerprinter, _ = NewFingerprinter(make([]byte, 32))
	for _, encoded := range []string{value, base64.StdEncoding.EncodeToString([]byte(value))} {
		t.Run(encoded, func(t *testing.T) {
			raw := strings.Repeat("safe data\n", 48000) + " " + encoded + " " + strings.Repeat("ordinary inert line\n", 18000)
			want := m.RedactString(context.Background(), raw)
			var out bytes.Buffer
			result, err := m.ScreenBytes(t.Context(), strings.NewReader(raw), &out, "", StreamPolicy{}, StreamBounds{InputBytes: 64 << 20, OutputBytes: 64 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 40}, nil, nil, nil)
			if err != nil || out.String() != want || !result.Redacted {
				t.Fatalf("catalog policy differs: err=%v equal=%v result=%+v", err, out.String() == want, result)
			}
		})
	}
}

func TestOriginalRuneBoundaryKeepsInvalidBytesAndWholeRunes(t *testing.T) {
	for _, value := range []string{strings.Repeat("\x80", 100), strings.Repeat("λ", 50), strings.Repeat("🙂", 25)} {
		for at := 1; at < len(value); at++ {
			boundary := originalRuneBoundary(value, at)
			if boundary > at || boundary < at-3 {
				t.Fatalf("invalid boundary %d -> %d", at, boundary)
			}
		}
	}
	raw := strings.Repeat("\x80", 3<<20)
	windows := screenWindows(raw, MaxScreenWindowBytes, screenWindowOverlapBytes)
	if len(windows) < 3 || windows[len(windows)-1].end != len(raw) {
		t.Fatalf("binary windows did not progress: %v", windows)
	}
}

func TestScreenBytesRejectsNilContextBeforeReadingOrWriting(t *testing.T) {
	input := bytes.NewBufferString("untouched source")
	var output bytes.Buffer
	m := &Matcher{}
	result, err := m.ScreenBytes(nil, input, &output, "", StreamPolicy{}, StreamBounds{InputBytes: 1024, OutputBytes: 1024, MemoryBytes: 8192, DetectorWork: 1024}, nil, nil, nil) //nolint:staticcheck // SA1012: nil is the deliberately malformed context this contract rejects.
	if err == nil || input.String() != "untouched source" || output.Len() != 0 || result.InputBytes != 0 || result.OutputBytes != 0 {
		t.Fatalf("nil context admitted screening: err=%v input=%q output=%q result=%+v", err, input.String(), output.String(), result)
	}
}

// A match ending past a window's harvest stop must not let the next window
// rescan the bytes it covered, or the stream finds overlapping occurrences the
// whole-field screen does not.
func TestStreamCursorStaysPastAMatchCrossingTheWindowStop(t *testing.T) {
	secret := "FFFF"
	raw := "0" + secret + "F" + strings.Repeat("0", 68)
	m := &Matcher{}
	m.SetScreenWindow(72, 71)
	m.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{managedValue(secret, testReference)}
	})
	want := m.RedactString(t.Context(), raw)
	var out bytes.Buffer
	_, err := m.ScreenBytes(t.Context(), strings.NewReader(raw), &out, "", StreamPolicy{}, StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 36}, nil, nil, nil)
	testutil.FailErr(t, "screen", err)
	if out.String() != want {
		t.Fatalf("stream %q, whole field %q", out.String(), want)
	}
}

func TestStreamCatalogWorkBudgetClassifiesAsStreamLimitError(t *testing.T) {
	rule := config.Rule{RuleID: "fixture", Description: "Synthetic fixture", Regex: regexp.MustCompile(`(?i)fixture_[a-z0-9]{12}`), Keywords: []string{"fixture"}}
	detector := detect.NewDetector(config.Config{Rules: map[string]config.Rule{"fixture": rule}, Keywords: map[string]struct{}{"fixture": {}}})
	m := &Matcher{detector: detector}
	var out bytes.Buffer
	_, err := m.ScreenBytes(t.Context(), strings.NewReader("fixture_123456abcdef ordinary line"), &out, "", StreamPolicy{}, StreamBounds{
		InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1,
	}, nil, nil, nil)
	var limit *StreamLimitError
	if !errors.As(err, &limit) || limit.Resource != "screen_work_units" || limit.Maximum != 1 || limit.Observed <= limit.Maximum || out.Len() != 0 {
		t.Fatalf("catalog work budget = %T (%v), limit=%+v, out=%d", err, err, limit, out.Len())
	}
	for _, tc := range []struct {
		raw, want string
	}{
		{"work", "screen_work_units"},
		{"allocation_bytes", "screen_memory_bytes"},
		{"input_bytes", "screen_input_bytes"},
		{"match_candidates", "screen_match_candidates"},
		{"limits", "limits"},
	} {
		if got := streamBudgetResource(tc.raw); got != tc.want {
			t.Fatalf("streamBudgetResource(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// Screening can stop anywhere. What it released by then is a beginning of what
// the whole screening releases, so a secret across its end leaves no piece there.
func TestStreamStoppedAnywhereReleasesNoPieceOfASecret(t *testing.T) {
	const managed, shaped = "orchard value 7731\nsecond line", "fixture_123456abcdef"
	rule := config.Rule{RuleID: "fixture", Description: "Synthetic fixture", Regex: regexp.MustCompile(`fixture_[a-z0-9]{12}`), Keywords: []string{"fixture"}}
	detector := detect.NewDetector(config.Config{Rules: map[string]config.Rule{"fixture": rule}, Keywords: map[string]struct{}{"fixture": {}}})
	stopped := &StreamLimitError{Resource: "screen_work_units", Maximum: 1, Observed: 2}
	for name, secret := range map[string]string{"managed": managed, "shaped": shaped} {
		t.Run(name, func(t *testing.T) {
			m := &Matcher{detector: detector}
			m.SetScreenWindow(256, 128)
			m.SetHarvestSource(func(context.Context) []HarvestedValue {
				return []HarvestedValue{managedValue(managed, testReference)}
			})
			screen := func(raw string, stopAt int) (string, error) {
				var out bytes.Buffer
				checks := 0
				_, err := m.ScreenBytes(t.Context(), strings.NewReader(raw), &out, "", StreamPolicy{}, StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 36}, nil, func() error {
					if checks++; checks == stopAt {
						return stopped
					}
					return nil
				}, nil)
				return out.String(), err
			}
			partial := 0
			for offset := range 300 {
				raw := strings.Repeat(".", offset) + " " + secret + " " + strings.Repeat(".", 600)
				whole, err := screen(raw, 0)
				testutil.FailErr(t, "screen whole", err)
				if strings.Contains(whole, secret) {
					t.Fatalf("offset %d: the whole screening released the secret", offset)
				}
				for stopAt := 1; ; stopAt++ {
					released, err := screen(raw, stopAt)
					if err == nil {
						break
					}
					if !strings.HasPrefix(whole, released) {
						t.Fatalf("offset %d, stop %d: released %q, not a beginning of %q", offset, stopAt, released, whole)
					}
					for n := 3; n <= len(secret); n++ {
						if strings.HasSuffix(released, secret[:n]) {
							t.Fatalf("offset %d, stop %d: a piece of the secret ends the release: %q", offset, stopAt, released)
						}
					}
					if released != "" && released != whole {
						partial++
					}
				}
			}
			if partial == 0 {
				t.Fatal("no stop released a part")
			}
		})
	}
}

// The capture of an output can stop anywhere too. The screening then treats the
// end as open: what it holds back is at most the word a secret can begin in.
func TestStreamCutAnywhereReleasesNoPieceOfASecret(t *testing.T) {
	const managed = "orchard value 7731\nsecond line"
	rules := map[string]config.Rule{}
	for id, expression := range map[string]string{
		"fixed":  `fixture_[a-z0-9]{12}`,
		"named":  `(?i)\b[\w.-]{0,20}token[ \t]*[=:][ \t]*["']?([a-z0-9]{10,})["']?\b`,
		"block":  `(?s)-----BEGIN KEY-----.{8,200}?-----END KEY-----`,
		"either": `\b(?:one|two)_(?:[a-f]{4}-){2}[a-f]{4}\b`,
	} {
		rules[id] = config.Rule{RuleID: id, Description: "Synthetic fixture", Regex: regexp.MustCompile(expression)}
	}
	m := &Matcher{detector: detect.NewDetector(config.Config{Rules: rules})}
	m.SetScreenWindow(512, 256)
	m.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{managedValue(managed, testReference)}
	})
	screen := func(t *testing.T, raw string, cut bool) string {
		t.Helper()
		var out bytes.Buffer
		_, err := m.ScreenBytes(t.Context(), strings.NewReader(raw), &out, "", StreamPolicy{ManagedEchoes: true, Cut: cut}, StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 36}, nil, nil, nil)
		testutil.FailErr(t, "screen", err)
		return out.String()
	}
	for name, secret := range map[string]string{
		"managed": managed,
		"encoded": base64.StdEncoding.EncodeToString([]byte("user:" + managed + "!")),
		"fixed":   "fixture_123456abcdef",
		"named":   `my.token = "abcdefghij0123456789"`,
		"block":   "-----BEGIN KEY-----\nabcd efgh\nijkl mnop\n-----END KEY-----",
		"either":  "two_abcd-efab-cdef",
	} {
		for _, filler := range []int{0, 100, 600} {
			t.Run(fmt.Sprintf("%s/%d", name, filler), func(t *testing.T) {
				before := strings.Repeat("plain words\n", filler/12) + "start "
				raw := before + secret + " after\n" + strings.Repeat("plain words\n", 60)
				whole := screen(t, raw, false)
				if strings.Contains(whole, secret) {
					t.Fatal("the whole screening released the secret")
				}
				for at := len(before) + 1; at < len(raw); at++ {
					released := screen(t, raw[:at], true)
					if !strings.HasPrefix(whole, released) {
						t.Fatalf("cut at %d: released %q, not a beginning of %q", at, released, whole)
					}
					if at < len(before)+len(secret) && !strings.HasPrefix(before, released) {
						t.Fatalf("cut at %d: a piece of the secret was released: %q", at, released)
					}
					if len(released) < len(before)-len("start ") {
						t.Fatalf("cut at %d: %q is missing from %q", at, before, released)
					}
				}
				if end := screen(t, raw, true); !strings.HasPrefix(whole, end) || len(whole)-len(end) > len("words\n") {
					t.Fatalf("a cut far past the secret held back %q", strings.TrimPrefix(whole, end))
				}
			})
		}
	}
}

// An end that another screen chose can lie in a value that only this one knows.
func TestScreenableEndNeverSplitsAValue(t *testing.T) {
	const managed = "orchard value fixture_1234"
	m := &Matcher{detector: detect.NewDetector(config.Config{Rules: map[string]config.Rule{
		"fixed": {RuleID: "fixed", Description: "Synthetic fixture", Regex: regexp.MustCompile(`fixture_[a-z0-9]{12}`)},
	}})}
	m.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{managedValue(managed, testReference)}
	})
	const text = "first " + managed + "56abcdef and last"
	for cut := range len(text) + 1 {
		for end := range cut + 1 {
			at, err := m.ScreenableEnd(t.Context(), text[:cut], end)
			testutil.FailErr(t, "find the end", err)
			if at > end {
				t.Fatalf("cut %d, end %d: moved on to %d", cut, end, at)
			}
			for _, value := range []string{managed, "fixture_123456abcdef"} {
				if start := strings.Index(text, value); start < at && at < start+len(value) {
					t.Fatalf("cut %d, end %d: shows %q, a piece of %q", cut, end, text[start:at], value)
				}
			}
		}
	}
}

// Holding back what a cut may have split costs at most the line the output was
// cut in: no rule of the shipped catalog may take ordinary text before it.
func TestStreamCutHoldsBackOnlyTheLineItCut(t *testing.T) {
	m, err := BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	m.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{managedValue("orchard value 7731", testReference)}
	})
	lines := []string{
		"2027-01-01T10:20:30Z INFO server started on port 8080 (pid 4242)\n",
		"ok  \tgithub.com/example/project/internal/store\t1.234s\n",
		"  \"name\": \"example\", \"version\": \"1.2.3\", \"private\": true,\n",
		"commit 3f786850e387550fdab836ed7e6dc881de23001b\n",
		"src/components/App.tsx:14:7 - error TS2304: Cannot find name 'token'.\n",
		"https://example.com/docs/guide?page=2&sort=asc\n",
		"config.key = value # the api key is read from the environment\n",
	}
	before := strings.Repeat(strings.Join(lines, ""), 40)
	for _, line := range lines {
		for _, at := range []int{0, 1, len(line) / 2, len(line) - 1} {
			raw := before + line[:at]
			var out bytes.Buffer
			_, err := m.ScreenBytes(t.Context(), strings.NewReader(raw), &out, "", StreamPolicy{ManagedEchoes: true, Cut: true},
				StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: StreamMemoryBytes, DetectorWork: StreamDetectorWork}, nil, nil, nil)
			testutil.FailErr(t, "screen", err)
			if out.Len() < len(before)-len(lines[len(lines)-1]) {
				t.Errorf("cut %d bytes into %q: held back %q", at, line, raw[out.Len():])
			}
		}
	}
}
