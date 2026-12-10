package secretmatch

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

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
