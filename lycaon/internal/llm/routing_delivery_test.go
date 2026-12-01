package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type transportProvider struct {
	scriptedStreamProvider
	send func(context.Context) (*http.Response, error)
}

func (p *transportProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.calls++
	resp, err := providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID: p.ID(), Model: req.Model, Send: p.send,
		Policy: providerretry.ProviderHTTPRetry{Transport: &providerretry.ProviderTransportRetry{MaxRetries: 1, MaxWaitMs: 1, BackoffMs: []int{1}}},
	})
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return okStream(), nil
}

func TestRoutingSharesDeliveredRetryBudget(t *testing.T) {
	for _, success := range []bool{true, false} {
		p := &transportProvider{scriptedStreamProvider: scriptedStreamProvider{id: "test"}}
		client := testRoutingWithProvider(t, p, NewCapacityGate(testCapacityPolicy()))
		synctest.Test(t, func(t *testing.T) {
			writes := 0
			p.send = func(ctx context.Context) (*http.Response, error) {
				writes++
				httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
				time.Sleep(time.Second)
				if success && writes == 2 {
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}
				return nil, context.DeadlineExceeded
			}
			var events []providerretry.RetryAttempt
			ctx := providerretry.WithRetryObserver(t.Context(), func(a providerretry.RetryAttempt) { events = append(events, a) })
			req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}}
			stream, _, err := client.openWithCapacity(ctx, &ModelSelection{ProviderID: p.ID(), Model: "m"}, req)
			if writes != 2 || p.calls != 1 || len(events) != 1 || events[0].Reason != providerretry.RetryReasonSilent || events[0].Delivery.Writes != 1 || events[0].Delivery.Elapsed != time.Second {
				t.Fatalf("writes=%d dispatches=%d events=%+v", writes, p.calls, events)
			}
			if success {
				if stream != nil {
					for range stream {
					}
				}
				testutil.FailErr(t, "open provider with the shared delivery budget", err)
				return
			}
			e, ok := failure.AsProviderSilent(err)
			if !ok || e.Attempts != 2 || e.Writes != 2 || e.Elapsed != 2*time.Second+time.Millisecond {
				t.Fatalf("silent error = %+v", e)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			_, _, err = client.openWithCapacity(canceled, &ModelSelection{ProviderID: p.ID(), Model: "m"}, req)
			if !errors.Is(err, context.Canceled) || writes != 2 {
				t.Fatalf("cooldown cancellation: err=%v writes=%d", err, writes)
			}
		})
	}
}
