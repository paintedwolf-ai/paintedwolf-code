package main

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestResourceGrowthUsesSteadyStateWindows(t *testing.T) {
	sampler := &processResourceSampler{baseline: 2, samples: []processResourceSample{
		{rssBytes: 1, fds: 1},
		{rssBytes: 100, fds: 20},
		{rssBytes: 110, fds: 21},
		{rssBytes: 120, fds: 22},
		{rssBytes: 130, fds: 23},
		{rssBytes: 140, fds: 24},
	}}
	result := summarizeResourceSamples(sampler.samples, sampler.baseline)
	if result.RSSGrowthBytes != 20 || result.FDGrowth != 2 {
		t.Fatalf("steady growth = RSS %d FDs %d, want 20 and 2", result.RSSGrowthBytes, result.FDGrowth)
	}
	if result.PeakRSSBytes != 140 || result.PeakFDs != 24 {
		t.Fatalf("peaks = RSS %d FDs %d", result.PeakRSSBytes, result.PeakFDs)
	}
}

func TestMergeResourceSummariesUsesFinalGrowthAndLifetimePeaks(t *testing.T) {
	got := mergeResourceSummaries([]resourceSummary{
		{Samples: 5, PeakRSSBytes: 500, RSSGrowthBytes: 100, PeakFDs: 20, FDGrowth: 8},
		{Samples: 7, PeakRSSBytes: 400, RSSGrowthBytes: 10, PeakFDs: 30, FDGrowth: 2},
	})
	if got.Samples != 12 || got.PeakRSSBytes != 500 || got.PeakFDs != 30 {
		t.Fatalf("merged lifetime resources = %+v", got)
	}
	if got.RSSGrowthBytes != 10 || got.FDGrowth != 2 {
		t.Fatalf("merged growth = RSS %d FDs %d, want final segment", got.RSSGrowthBytes, got.FDGrowth)
	}
}

func TestUint64DeltaSaturatesWithoutWrapping(t *testing.T) {
	const maxSigned = int64(1<<63 - 1)
	for _, test := range []struct {
		name              string
		current, baseline uint64
		want              int64
	}{
		{name: "growth", current: 12, baseline: 5, want: 7},
		{name: "shrink", current: 5, baseline: 12, want: -7},
		{name: "positive saturation", current: ^uint64(0), want: maxSigned},
		{name: "negative saturation", baseline: ^uint64(0), want: -maxSigned},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := uint64Delta(test.current, test.baseline); got != test.want {
				t.Fatalf("uint64Delta(%d, %d) = %d, want %d", test.current, test.baseline, got, test.want)
			}
		})
	}
}

func TestRSSMeasurementRejectsMissingAndInvalidValues(t *testing.T) {
	for _, value := range []string{"", "unavailable", "0", "-1", "9223372036854775807", "10 20"} {
		t.Run(value, func(t *testing.T) {
			if got, err := parseRSSBytes(value); err == nil || got != 0 {
				t.Fatalf("parseRSSBytes(%q) = %d, %v; want invalid measurement", value, got, err)
			}
		})
	}
	if got, err := parseRSSBytes(" 42\n"); err != nil || got != 42*1024 {
		t.Fatalf("valid RSS = %d, %v", got, err)
	}
}

func TestResourceSamplerPreservesMeasurementFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sampler := startProcessResourceSampler(ctx, os.Getpid())
	summary, err := sampler.finish()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sampling error = %v; want cancellation", err)
	}
	if summary.Samples != 0 {
		t.Fatalf("failed measurements counted as %d samples", summary.Samples)
	}
}

func TestFDMeasurementRequiresNumericDescriptors(t *testing.T) {
	if count, err := parseFDCount("f7\n", context.Canceled); count != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted descriptor measurement = %d, %v", count, err)
	}
	for _, test := range []struct {
		name   string
		output string
		want   int
	}{
		{"empty", "", 0},
		{"metadata only", "p123\nfcwd\nftxt\nn/tmp/file\n", 0},
		{"invalid fields", "f\nf-1\nf+1\nf12u\nf 3\nf2147483648\n", 0},
		{"mixed", "p123\nfcwd\nf0\nn/dev/null\nf12u\nf42\nftxt\nf999", 3},
		{"truncated measurement", "f7\n" + strings.Repeat("x", 1<<17), 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			count, err := parseFDCount(test.output, nil)
			if count != test.want || (err != nil) != (test.want == 0) {
				t.Fatalf("descriptor count = %d, %v, want %d and an error only for missing measurements", count, err, test.want)
			}
		})
	}
}

func TestCurrentFDCountMatchesPlatformSupport(t *testing.T) {
	count, err := currentFDCount(t.Context(), os.Getpid())
	if runtime.GOOS == "darwin" {
		if err != nil || count <= 0 {
			t.Fatalf("currentFDCount on darwin = %d, %v; want positive count", count, err)
		}
		return
	}
	if err == nil {
		t.Fatalf("currentFDCount on %s = %d, nil; want unsupported error", runtime.GOOS, count)
	}
}
