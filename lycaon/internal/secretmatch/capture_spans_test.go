package secretmatch

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/regexp"
)

type captureFixture struct{ before, capture, after string }

func (f captureFixture) text() string { return f.before + f.capture + f.after }

func TestCapturePositionsPreserveRepeatedEvidence(t *testing.T) {
	t.Parallel()
	// The public prefix may contain the same bytes as the selected capture.
	const value = "SampleFixtureValue27"
	const pattern = `<(` + value + `)>\[(` + value + `|λrom\nλmore)\]\{fixture-right-boundary\}`
	rule := gconfig.Rule{RuleID: "fixture", Regex: regexp.MustCompile(pattern), SecretGroup: 2}
	cfg := gconfig.Config{Rules: map[string]gconfig.Rule{rule.RuleID: rule}, OrderedRules: []string{rule.RuleID}}
	d := detect.NewDetector(cfg)
	d.MaxDecodeDepth = 2
	m := &Matcher{detector: d, ocr: newOCRState(cfg, ocrConfusionCatalog{})}
	const window, overlap = 2048, 512
	m.SetScreenWindow(window, overlap)

	encode := func(s string) string { return hex.EncodeToString([]byte(s)) }
	left, right := "<"+value+">[", "]{fixture-right-boundary}"
	raw := captureFixture{left, value, right}
	forms := []captureFixture{raw, {left, "λrom\nλmore", right}}
	// Exercise capture inside a replacement, outside a replacement on either
	// side, and between multiple replacements, at each supported decode depth.
	for range d.MaxDecodeDepth {
		left, valueBytes, rightBytes := encode(value), encode(raw.capture), encode("fixture-right-boundary")
		forms = append(forms,
			captureFixture{"<" + left + ">[", value, raw.after},
			captureFixture{raw.before, valueBytes, raw.after},
			captureFixture{raw.before, value, "]{" + rightBytes + "}"},
			captureFixture{"<" + left + ">[", value, "]{" + rightBytes + "}"},
			captureFixture{"", encode(raw.text()), ""},
		)
		prior := encode
		encode = func(s string) string { return hex.EncodeToString([]byte(prior(s))) }
	}
	for _, form := range forms {
		// Straddle a window with one occurrence and repeat it on that line
		// and another. Build the oracle from the planted byte boundaries.
		var input, output strings.Builder
		var spans, streamSpans []ByteSpan
		padding := "λ " + strings.Repeat(".", window-len(form.text())/2)
		input.WriteString(padding)
		output.WriteString(padding)
		for _, sep := range []string{" ", " ", "\n雪 "} {
			input.WriteString(sep + form.before)
			output.WriteString(sep + form.before)
			start := input.Len()
			input.WriteString(form.capture)
			spans = append(spans, ByteSpan{start, input.Len()})
			for _, line := range strings.Split(form.capture, "\n") {
				streamSpans = append(streamSpans, ByteSpan{start, start + len(line)})
				start += len(line) + 1
			}
			output.WriteString(RedactedMarker + strings.Repeat("\n"+RedactedMarker, strings.Count(form.capture, "\n")))
			input.WriteString(form.after)
			output.WriteString(form.after)
		}
		text, want := input.String(), output.String()
		for _, label := range []string{"", "α"} {
			got := MatchByteSpans(text, m.ScreenLabeledContext(t.Context(), label, text))
			if !slices.Equal(got, spans) || m.RedactLabeled(t.Context(), label, text) != want {
				t.Fatalf("whole field %q, capture form %+v: got spans %v, want %v", label, form, got, spans)
			}
			var out strings.Builder
			var observed []ByteSpan
			bounds := StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 30}
			_, err := m.ScreenBytes(t.Context(), strings.NewReader(text), &out, label, StreamPolicy{}, bounds, nil, nil, func(_ context.Context, span StreamSpan) error {
				observed = append(observed, ByteSpan{int(span.InputStart), int(span.InputEnd)})
				return nil
			})
			if err != nil || out.String() != want || !slices.Equal(observed, streamSpans) {
				t.Fatalf("stream field %q, capture form %+v: spans %v, want %v; err %v", label, form, observed, streamSpans, err)
			}
		}
		if got := MatchByteSpans(text, m.ScreenOCR(text)); !slices.Equal(got, spans) || m.RedactOCRString(t.Context(), text) != want {
			t.Fatalf("OCR capture form %+v: got spans %v, want %v", form, got, spans)
		}
	}
}

func TestSpecificFindingSuppressesOnlyCoveredGenericOccurrences(t *testing.T) {
	t.Parallel()
	const value = "SampleFixtureValue27"
	const generic, specific = "fixture-generic", "fixture-specific"
	cfg := gconfig.Config{Rules: map[string]gconfig.Rule{
		generic:  {RuleID: generic, Regex: regexp.MustCompile(value)},
		specific: {RuleID: specific, Regex: regexp.MustCompile(`[<\[]((?:detail:)?` + value + `)[>\]]`)},
	}, OrderedRules: []string{generic, specific}}
	m := &Matcher{detector: detect.NewDetector(cfg)}
	forms := []captureFixture{{"", value, ""}, {"<", value, ">"}, {"[", "detail:" + value, "]"}}
	type occurrence struct {
		rule       string
		start, end int
	}
	for _, left := range forms {
		for _, right := range forms {
			var input, output strings.Builder
			want := map[occurrence]int{}
			for _, f := range []captureFixture{left, right} {
				input.WriteString(" · " + f.before)
				output.WriteString(" · " + f.before)
				at := input.Len()
				input.WriteString(f.capture)
				rule := specific
				if f.before == "" {
					rule = generic
				}
				want[occurrence{rule, at, input.Len()}]++
				input.WriteString(f.after)
				output.WriteString(RedactedMarker + f.after)
			}
			text := input.String()
			//nolint:staticcheck // DetectContext takes the fork's fragment type.
			findings := m.detector.DetectContext(t.Context(), detect.Fragment{Raw: text})
			got := map[occurrence]int{}
			for _, f := range findings {
				got[occurrence{f.RuleID, f.SecretStart, f.SecretEnd}]++
			}
			if !maps.Equal(got, want) || m.RedactString(t.Context(), text) != output.String() {
				t.Fatalf("occurrences on %q: got %v, want %v", text, got, want)
			}
			var out strings.Builder
			_, err := m.ScreenBytes(t.Context(), strings.NewReader(text), &out, "", StreamPolicy{}, StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 30}, nil, nil, nil)
			testutil.FailErr(t, "project generic and specific findings", err)
			if out.String() != output.String() {
				t.Fatalf("stream projection of %q: got %q, want %q", text, out.String(), output.String())
			}
		}
	}
}

func TestCaptureSelectionPreservesOptionalAndBoundarySemantics(t *testing.T) {
	t.Parallel()
	const text = "SampleFixtureValue27"
	pattern := regexp.MustCompile(`^(missing)?(` + text + `)$`)
	for _, group := range []int{0, 1, 2} {
		const content, path = "content", "path"
		cfg := gconfig.Config{Rules: map[string]gconfig.Rule{
			content: {RuleID: content, Regex: pattern, SecretGroup: group},
			path:    {RuleID: path, Path: regexp.MustCompile(`\.fixture$`)},
		}, OrderedRules: []string{content, path}}
		m := &Matcher{detector: detect.NewDetector(cfg)}
		//nolint:staticcheck // DetectContext takes the fork's fragment type.
		findings := m.detector.DetectContext(t.Context(), detect.Fragment{Raw: text, FilePath: "document.fixture"})
		type selected struct {
			value      string
			start, end int
		}
		got := map[string]selected{}
		for _, f := range findings {
			got[f.RuleID] = selected{f.Secret, f.SecretStart, f.SecretEnd}
			original, err := json.Marshal(f)
			testutil.FailErr(t, "encode finding", err)
			f.SecretStart, f.SecretEnd = f.SecretStart+10, f.SecretEnd+20
			changed, err := json.Marshal(f)
			testutil.FailErr(t, "encode finding with shifted internal interval", err)
			if !bytes.Equal(original, changed) {
				t.Fatal("internal source interval changed serialized finding")
			}
		}
		value := text
		if group == 1 {
			value = ""
		}
		want := map[string]selected{content: {value, 0, len(text)}, path: {}}
		if !maps.Equal(got, want) || m.RedactString(t.Context(), text) != RedactedMarker {
			t.Fatalf("group %d: got %v, want %v with full capture redacted", group, got, want)
		}
	}
}
