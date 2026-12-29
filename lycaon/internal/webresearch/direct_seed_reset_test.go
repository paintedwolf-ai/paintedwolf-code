package webresearch

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
)

type resetStreamingSummarizer struct {
	events []llm.StreamEvent
	result string
}

func (s *resetStreamingSummarizer) Summarize(_ context.Context, _, _ string, _ int) (string, error) {
	return s.result, nil
}

func (s *resetStreamingSummarizer) SummarizeStream(_ context.Context, _, _ string, _ int, onEvent func(llm.StreamEvent)) (string, error) {
	for _, ev := range s.events {
		if onEvent != nil {
			onEvent(ev)
		}
	}
	return s.result, nil
}

func TestDirectSeedPlanPickerClearsStreamBufferOnReset(t *testing.T) {
	good := `{"seeds":["https://docs.example.com/guide","https://api.example.com/ref"],"leads":[]}`
	d := &directDiscoverer{
		discovery: NewDiscovery(nil),
		summarizer: &resetStreamingSummarizer{
			events: []llm.StreamEvent{
				{Delta: `{"seeds":["https://broken.invalid/`},
				{Reset: true},
				{Delta: good[:35]},
				{Delta: good[35:]},
			},
			result: good,
		},
	}

	var streamedHosts []string
	raw, err := d.seedCall(t.Context(), "pick seeds", 10, "example docs", func(base string, _ []string) {
		streamedHosts = append(streamedHosts, base)
	})
	testutil.FailErr(t, "seedCall", err)
	if raw != good {
		t.Fatalf("raw = %q, want %q", raw, good)
	}
	for _, h := range streamedHosts {
		if h == "https://broken.invalid" {
			t.Fatalf("abandoned attempt host leaked into streamedHosts: %v", streamedHosts)
		}
	}
	if len(streamedHosts) == 0 || streamedHosts[0] != "https://docs.example.com" {
		t.Fatalf("streamedHosts = %v, want https://docs.example.com parsed cleanly after reset", streamedHosts)
	}
}
