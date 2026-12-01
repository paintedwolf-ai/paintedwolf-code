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
	_, sessions := contractfixture.CreateLifecycleFixture(t, handler, []string{"under pressure"})
	vaultPath := "/v1/sessions/" + sessions[0].ID + "/vault"
	controller := descriptors.Process()
	listener, err := controller.Listen(t.Context(), "tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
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
	if len(held) < 2 {
		t.Fatal("ordinary connection allowance too small for fixture")
	}
	// Leave exactly one ordinary slot. The SSE will own it until this test closes its body.
	held[len(held)-1].Release()
	held = held[:len(held)-1]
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
	for _, tc := range []struct {
		path   string
		auth   bool
		status int
	}{
		{"/v1/settings/approvals", false, http.StatusUnauthorized},
		{"/v1/events", false, http.StatusUnauthorized},
		{"/v1/events", true, http.StatusTooManyRequests},
		{vaultPath, false, http.StatusUnauthorized},
		{vaultPath, true, http.StatusOK},
		{"/v1/sessions/missing/vault", true, http.StatusNotFound},
		{"/v1/settings/approvals", true, http.StatusOK},
	} {
		t.Run(fmt.Sprintf("%s-%t", tc.path, tc.auth), func(t *testing.T) {
			resp := request(ctx, tc.path, tc.auth)
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("got %s, want %d", resp.Status, tc.status)
			}
			if tc.status == http.StatusOK && tc.path == vaultPath {
				var vault wire.ChatVault
				if err := json.NewDecoder(resp.Body).Decode(&vault); err != nil || vault.ChatSessionID != sessions[0].ID || vault.Unlocked {
					t.Fatalf("unexpected chat vault state: %+v %v", vault, err)
				}
			}
			if tc.status == http.StatusOK && tc.path == "/v1/settings/approvals" {
				var cfg wire.ApprovalConfigResponse
				if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil || cfg.ApprovalPosture == "" {
					t.Fatalf("invalid protected settings read: %v", err)
				}
			}
		})
	}
}
