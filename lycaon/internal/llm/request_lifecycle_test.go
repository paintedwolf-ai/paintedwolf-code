package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type lifecycleLogBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *lifecycleLogBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(data)
}
func (b *lifecycleLogBuffer) text() string { b.mu.Lock(); defer b.mu.Unlock(); return b.data.String() }

func TestRequestLifecycleScreensBeforeTransportAndRecordsSafeTimings(t *testing.T) {
	var logs lifecycleLogBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		if bytes.Contains(body, []byte(modelScreenGitHubToken)) {
			t.Error("unscreened secret reached transport")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	t.Cleanup(server.Close)
	decision := secretmatch.Withhold
	screen := NewModelSecretScreen(modelScreenMatcher(t), func(_ context.Context, _ secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: decision}, nil
	})
	screen.SetManagedSecretEvidence(func(ctx context.Context, _, _ string) ([]secretmatch.Remembered, error) {
		observe := CredentialRootWaitRecorder(ctx)
		if observe == nil {
			t.Fatal("provider evidence wait has no lifecycle recorder")
		}
		observe(tools.CredentialRootWait{RootID: "root-fixture", Duration: 7 * time.Millisecond})
		return nil, nil
	})
	if observe := CredentialRootWaitRecorder(t.Context()); observe != nil {
		t.Fatal("request-less context has a credential wait recorder")
	}
	driver := openaicompat.New("local", server.URL, "", []modelinfo.Entry{{ID: "model"}})
	provider := &lifecycleProvider{Provider: &secretScreenedProvider{
		inner: &dispatchProvider{Provider: driver}, screen: screen, destination: ScreenDestination{ID: "local"},
	}}
	dispatched := 0
	ctx := WithDispatchObserver(t.Context(), func() { dispatched++ })
	req := modelSecretRequest()
	req.Model = "model"
	req.Debug.CallID = "first"
	if _, err := provider.Complete(ctx, req); !errors.Is(err, ErrModelRequestSecretWithheld) {
		t.Fatalf("screen refusal = %v", err)
	}
	if requests.Load() != 0 || dispatched != 0 {
		t.Fatal("withheld request reached transport")
	}
	decision = secretmatch.SendRedacted
	req.Debug.CallID = "second"
	_, err := provider.Complete(ctx, req)
	testutil.FailErr(t, "screened completion", err)
	if requests.Load() != 1 || dispatched != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
	text := logs.text()
	exposure.Absent(t, text, modelScreenGitHubToken)
	phases := map[string][]string{}
	for _, line := range bytes.Split([]byte(text), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var row struct {
			Msg    string `json:"msg"`
			CallID string `json:"call_id"`
			Phase  string `json:"phase"`
			RootID string `json:"root_id"`
			WaitMS int    `json:"wait_ms"`
		}
		testutil.FailErr(t, "decode timing log", json.Unmarshal(line, &row))
		if row.Msg != "model request phase" {
			continue
		}
		if row.Phase == "root_readiness_wait" && (row.RootID != "root-fixture" || row.WaitMS != 7) {
			t.Fatalf("incorrect root wait record: %+v", row)
		}
		if row.Phase != "" {
			phases[row.CallID] = append(phases[row.CallID], row.Phase)
		}
	}
	want := []string{"preparing", "root_readiness_wait", "screened", "dispatch", "connection_wait", "connected", "request_written", "response_started", "finished"}
	got := phases["second"]
	if len(got) != len(want) || !slices.Equal(got[:4], want[:4]) || got[len(got)-1] != "finished" {
		t.Fatalf("request phases = %v", got)
	}
	for _, phase := range want {
		if !slices.Contains(got, phase) {
			t.Fatalf("missing phase %s", phase)
		}
	}
	if !slices.Equal(phases["first"], []string{"preparing", "root_readiness_wait", "screened", "finished"}) {
		t.Fatalf("refused phases = %v", phases["first"])
	}
}

func TestCredentialCoverageDenialStopsTwoProviderTransports(t *testing.T) {
	issue := &projectroot.CoverageIssue{Message: "Part of project root \"example\" cannot be read. Credential screening is incomplete."}
	var writes, dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	t.Cleanup(server.Close)
	screen := NewModelSecretScreen(modelScreenMatcher(t), nil)
	screen.SetManagedSecretEvidence(func(context.Context, string, string) ([]secretmatch.Remembered, error) { return nil, issue })
	ctx := WithDispatchObserver(t.Context(), func() { dispatches.Add(1) })
	for _, id := range []string{"foreground-provider", "auxiliary-provider"} {
		driver := openaicompat.New(id, server.URL, "", []modelinfo.Entry{{ID: "model"}})
		p := &lifecycleProvider{Provider: &secretScreenedProvider{inner: &dispatchProvider{Provider: driver}, screen: screen, destination: ScreenDestination{ID: id}}}
		for _, text := range []string{"hello", "sample-restored-3258", "earlier synthetic protected tool output"} {
			req := modelSecretRequest()
			req.Model = "model"
			req.Messages[0].Content = text
			if _, err := p.Complete(ctx, req); !errors.Is(err, issue) || err.Error() != issue.Error() {
				t.Fatalf("%s admission: %v", id, err)
			}
		}
	}
	if writes.Load() != 0 || dispatches.Load() != 0 {
		t.Fatalf("incomplete coverage reached dispatch=%d HTTP=%d", dispatches.Load(), writes.Load())
	}
}
