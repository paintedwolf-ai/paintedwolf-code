package secretmatch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestStreamUncertainSuffixLinearBoundedAndCancelable(t *testing.T) {
	// 30 KiB repeated-prefix secret (non-base64 '!' avoids echo-decoding work)
	// with a 16 KiB matching suffix input: quadratic prefix checking would take
	// ~134M comparisons; linear KMP completes in O(m + tailLen) (~46.4K ops).
	repeated := strings.Repeat("!", 30000) + "Z"
	matcher := &Matcher{}
	matcher.SetHarvestSource(func(context.Context) []HarvestedValue {
		return []HarvestedValue{{
			Secret:         repeated,
			RuleID:         ManagedRuleID,
			Title:          ManagedRuleTitle,
			Source:         SourceRememberedMatch,
			NonDisclosable: true,
			Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}",
		}}
	})

	input := "benign\n" + strings.Repeat("!", 16383)
	bounds := StreamBounds{
		InputBytes:   1 << 20,
		OutputBytes:  1 << 20,
		MemoryBytes:  StreamMemoryBytes,
		DetectorWork: StreamDetectorWork,
	}

	var out bytes.Buffer
	trackPolicy := StreamPolicy{ManagedEchoes: true, TrackUncertainSuffix: true}
	res, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes repeated-prefix failed: %v", err)
	}
	if res.UncertainSuffixBytes != 16383 {
		t.Fatalf("UncertainSuffixBytes = %d, want 16383", res.UncertainSuffixBytes)
	}

	// Nonmatching suffix resolves safely with UncertainSuffixBytes == 0.
	out.Reset()
	resNonMatch, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input+"X"), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes nonmatch failed: %v", err)
	}
	if resNonMatch.UncertainSuffixBytes != 0 {
		t.Fatalf("nonmatching suffix UncertainSuffixBytes = %d, want 0", resNonMatch.UncertainSuffixBytes)
	}

	// Tight DetectorWork limit (above base screening ~16.4K but below KMP suffix
	// work ~46.4K) fails closed with *StreamLimitError when TrackUncertainSuffix
	// is enabled, while unrelated callers (TrackUncertainSuffix=false) succeed.
	tight := bounds
	tight.DetectorWork = 30000
	out.Reset()
	_, err = matcher.ScreenBytes(t.Context(), strings.NewReader(input), &out, "capture.process", trackPolicy, tight, nil, nil, nil)
	var limErr *StreamLimitError
	if !errors.As(err, &limErr) {
		t.Fatalf("expected *StreamLimitError under tight DetectorWork, got %v", err)
	}

	// Unrelated callers (TrackUncertainSuffix=false) must NOT consume budget or fail under the same tight limit.
	out.Reset()
	resDefault, err := matcher.ScreenBytes(t.Context(), strings.NewReader(input), &out, "capture.process", StreamPolicy{ManagedEchoes: true}, tight, nil, nil, nil)
	if err != nil {
		t.Fatalf("unrelated caller without TrackUncertainSuffix failed under tight DetectorWork: %v", err)
	}
	if resDefault.UncertainSuffixBytes != 0 {
		t.Fatalf("unrelated caller UncertainSuffixBytes = %d, want 0", resDefault.UncertainSuffixBytes)
	}

	// Canceled context fails closed with context.Canceled.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	out.Reset()
	_, err = matcher.ScreenBytes(cancelCtx, strings.NewReader(input), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestStreamUncertainSuffixCatalogAndEncodedAcrossBoundaries(t *testing.T) {
	t.Parallel()

	m, err := New()
	if err != nil {
		t.Fatalf("New matcher: %v", err)
	}
	bounds := StreamBounds{
		InputBytes:   1 << 20,
		OutputBytes:  1 << 20,
		MemoryBytes:  StreamMemoryBytes,
		DetectorWork: StreamDetectorWork,
	}
	trackPolicy := StreamPolicy{ManagedEchoes: true, TrackUncertainSuffix: true}

	// 1. Catalog-detector-only synthetic secret (zero harvested needles) split mid-line:
	// the incomplete trailing line MUST be held back (UncertainSuffixBytes > 0) so
	// no partial secret is published before the rest of the line arrives.
	partialCatalog := "safe-line\ntoken=AKIAIOSFODNN"
	var out bytes.Buffer
	res, err := m.ScreenBytes(t.Context(), strings.NewReader(partialCatalog), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes partial catalog: %v", err)
	}
	wantHold := len("token=AKIAIOSFODNN")
	if res.UncertainSuffixBytes < wantHold {
		t.Fatalf("catalog partial UncertainSuffixBytes = %d, want >= %d", res.UncertainSuffixBytes, wantHold)
	}

	// 2. Complete benign newline-terminated line with catalog detector active:
	// UncertainSuffixBytes MUST be 0 so benign live output is visible immediately.
	out.Reset()
	resBenign, err := m.ScreenBytes(t.Context(), strings.NewReader("server listening on :8080\n"), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes benign line: %v", err)
	}
	if resBenign.UncertainSuffixBytes != 0 {
		t.Fatalf("benign newline-terminated line UncertainSuffixBytes = %d, want 0", resBenign.UncertainSuffixBytes)
	}

	// 3. Unclosed multi-line PEM block MUST be held from -----BEGIN even across newlines.
	partialPEM := "header\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n"
	out.Reset()
	resPEM, err := m.ScreenBytes(t.Context(), strings.NewReader(partialPEM), &out, "capture.process", trackPolicy, bounds, nil, nil, nil)
	if err != nil {
		t.Fatalf("ScreenBytes partial PEM: %v", err)
	}
	wantPEMHold := len("-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n")
	if resPEM.UncertainSuffixBytes < wantPEMHold {
		t.Fatalf("partial PEM UncertainSuffixBytes = %d, want >= %d", resPEM.UncertainSuffixBytes, wantPEMHold)
	}
}
