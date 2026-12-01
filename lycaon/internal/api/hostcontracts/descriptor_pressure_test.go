package hostcontracts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHeldEventStreamPreservesAuthorizedControl(t *testing.T) {
	handler, _, _ := contractfixture.NewSettingsTestServer(t)
	controller := descriptors.Process()
	listener, err := controller.Listen(t.Context(), "tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
	server := &http.Server{Handler: handler, ConnContext: descriptors.ConnectionContext, ReadHeaderTimeout: time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() { server.Close(); <-done }()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	base := "http://" + listener.Addr().String()
	request := func(ctx context.Context, path string, auth bool) *http.Response {
		t.Helper()
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		testutil.FailErr(t, "build request", e)
		if auth {
			req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
		}
		resp, e := client.Do(req)
		testutil.FailErr(t, "send request", e)
		return resp
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	stream := request(ctx, "/v1/events", true)
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK {
		t.Fatal(stream.Status)
	}
	var held []*descriptors.Lease
	for {
		l, ok := controller.TryAcquire(descriptors.Socket, 1)
		if !ok {
			break
		}
		held = append(held, l)
	}
	defer func() {
		for _, l := range held {
			l.Release()
		}
	}()
	// Consume the ordinary Accept already in flight when saturation began.
	warm := request(ctx, "/v1/settings/approvals", true)
	warm.Body.Close()
	for _, tc := range []struct {
		path   string
		auth   bool
		status int
	}{
		{"/v1/settings/approvals", false, http.StatusUnauthorized},
		{"/v1/events", false, http.StatusUnauthorized},
		{"/v1/events", true, http.StatusTooManyRequests},
		{"/v1/settings/approvals", true, http.StatusOK},
	} {
		t.Run(fmt.Sprintf("%s-%t", tc.path, tc.auth), func(t *testing.T) {
			// Release of the first ordinary connection can leave one spare. Refill it.
			for {
				l, ok := controller.TryAcquire(descriptors.Socket, 1)
				if !ok {
					break
				}
				held = append(held, l)
			}
			resp := request(ctx, tc.path, tc.auth)
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("got %s, want %d", resp.Status, tc.status)
			}
			if tc.status == http.StatusOK {
				var cfg wire.ApprovalConfigResponse
				if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil || cfg.ApprovalPosture == "" {
					t.Fatalf("invalid protected settings read: %v", err)
				}
			}
		})
	}
}
