package openaicompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOpenAICompatStreamRetryCountsEachPhysicalSend(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":200,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":140}}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	p := New("openai-test", srv.URL, "sk-secret", []modelinfo.Entry{{ID: "gpt-4o"}}).
		WithHTTPRetry(providerretry.ProviderHTTPRetry{
			Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{http.StatusServiceUnavailable}},
		}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{
			WindowMs: 30000, InitialBackoffMs: 1, MaxBackoffMs: 2,
		}))
	defer p.CloseIdleConnections()

	capture := &modelcall.RequestControlCapture{}
	ch, err := p.Stream(context.Background(), modelcall.CompletionRequest{
		Model:          "gpt-4o",
		ControlCapture: capture,
		Messages:       []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	testutil.FailErr(t, "openaicompat Stream", err)
	for range ch {
	}

	if capture.SerializationCount() != 1 || capture.PhysicalAttemptCount() != 2 {
		t.Fatalf("counts = (%d, %d), want (1, 2)", capture.SerializationCount(), capture.PhysicalAttemptCount())
	}
}
