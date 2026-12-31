package events

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPublisherCloseReportsErrorWhenAttentionStillInFlight(t *testing.T) {
	source := blockedAttentionSource{entered: make(chan struct{}), release: make(chan struct{})}
	hub := &countedPublishHub{}
	p := &Publisher{Hub: hub, Attention: source}
	p.PublishAttention(t.Context())
	select {
	case <-source.entered:
	case <-t.Context().Done():
		t.Fatal("attention rebuild did not start")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i := range 50 {
		if err := p.Close(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("attempt %d: Close with unfinished attention = %v, want context.Canceled", i, err)
		}
	}

	close(source.release)
	testutil.FailErr(t, "drain attention after release", p.Close(t.Context()))
}
