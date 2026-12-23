package httpaction

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestStreamPreservesPortAndRouteDecisions(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	t.Cleanup(restoreResolver)
	t.Cleanup(func() { confine.SetEgressPostureResolver(nil) })
	confine.SetEgressPostureResolver(func(confine.EgressCommand) confine.EgressPosture { return confine.PostureAsk })
	var asks int
	confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		asks++
		return false
	})
	for _, tc := range []struct {
		name    string
		cap     map[string]any
		code    string
		reviews int
	}{
		{"no-grant", nil, policycode.SandboxTryLoopbackConnect.String(), 0},
		{"wrong-port", loopbackCapability(t, other.URL), policycode.SandboxTryLoopbackConnect.String(), 0},
		{"route-denied", loopbackCapability(t, server.URL), "HTTP_REQUEST_HOST_DENIED", 1},
	} {
		for _, streamed := range []bool{false, true} {
			opts := ExchangeOptions{}
			if streamed {
				opts.StreamBody = func(outboundhttp.ResponseHead, io.Reader) error {
					t.Error("refused request reached callback")
					return nil
				}
			}
			args := map[string]any{"url": server.URL}
			if tc.cap != nil {
				args["capability_request"] = tc.cap
			}
			before := asks
			_, err := Perform(t.Context(), Deps{Boundary: testBoundary()}, args, sessionContext(t.TempDir(), tc.name+strconv.FormatBool(streamed)), opts)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code.String() != tc.code || hits.Load() != 0 || asks-before != tc.reviews {
				t.Errorf("%s stream=%v refusal=%v hits=%d reviews=%d", tc.name, streamed, err, hits.Load(), asks-before)
			}
		}
	}
}

func TestStreamRefusesCrossOriginBodyReplay(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
	defer target.Close()
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var starts atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts.Add(1)
			http.Redirect(w, r, target.URL, status)
		}))
		t.Cleanup(origin.Close)
		tc := sessionContext(t.TempDir(), "body-redirect")
		tc.Local.LoopbackConnectGranted = true
		args := map[string]any{"url": origin.URL, "method": "POST", "body_text": "ordinary body", "redirects": "safe"}
		for _, streamed := range []bool{false, true} {
			opts := ExchangeOptions{}
			if streamed {
				opts.StreamBody = func(outboundhttp.ResponseHead, io.Reader) error {
					t.Error("refused redirect reached callback")
					return nil
				}
			}
			_, err := Perform(t.Context(), Deps{Boundary: testBoundary()}, args, tc, opts)
			var redirect *outboundhttp.RedirectError
			if !errors.As(err, &redirect) || toolrejection.AsToolReject(err).Code != policycode.HttpRequestFailed {
				t.Fatalf("cross-origin %d stream=%v did not fail at redirect: %v", status, streamed, err)
			}
		}
		if starts.Load() != 2 || targetHits.Load() != 0 {
			t.Fatalf("cross-origin %d dispatch counts origin=%d target=%d", status, starts.Load(), targetHits.Load())
		}
	}
}

func TestStreamCancellationKeepsDispatchedDelivery(t *testing.T) {
	service, _ := managedRequestService(t)
	meta := hostSecret(t, service, "stream-cancel", "Stream", "generated-fixture-for-cancellation")
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		_, _ = io.WriteString(w, "test\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	tc := sessionContext(t.TempDir(), "stream-cancel")
	args := map[string]any{"url": server.URL, "auth": map[string]any{"scheme": "basic", "username": "user", "password": meta.Reference}, "capability_request": loopbackCapability(t, server.URL)}
	res, err := service.Resolve(t.Context(), args, secretcap.ResolveContext{ProjectID: testdbseed.DefaultProjectID, ToolName: "http_request", ToolCallID: tc.Identity.ToolCallID})
	testutil.FailErr(t, "resolve request", err)
	tc.Effects.CanonicalArgs, tc.Effects.Secrets = args, res
	ctx, cancel := context.WithCancel(secretcap.WithResolution(t.Context(), res))
	defer cancel()
	var reviewed, ran bool
	deps := Deps{Boundary: testBoundary(), SecretMatcher: testSecretMatcher(t), SecretAsk: func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		reviewed = true
		return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
	}}
	_, err = Perform(ctx, deps, res.Arguments, tc, ExchangeOptions{StreamBody: func(head outboundhttp.ResponseHead, r io.Reader) error {
		ran = true
		var first [5]byte
		_, readErr := io.ReadFull(r, first[:])
		testutil.FailErr(t, "read first body bytes", readErr)
		cancel()
		_, readErr = io.Copy(io.Discard, r)
		if !errors.Is(readErr, context.Canceled) {
			t.Error("waiting stream did not return context cancellation")
		}
		return readErr
	}})
	res.Finish(t.Context())
	var failure *TransportFailure
	if !errors.As(err, &failure) || failure.ResponseBytes != 5 || failure.BodyComplete {
		t.Error("cancelled transfer did not report five received bytes and an unfinished body")
	}
	if !reviewed || !ran || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled stream reviewed=%v callback=%v cancellation=%v", reviewed, ran, errors.Is(err, context.Canceled))
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("cancelled connection remained open")
	}
	history, err := service.Uses(t.Context(), testdbseed.DefaultProjectID, meta.Reference, 0)
	testutil.FailErr(t, "read delivery history", err)
	if len(history.Items) != 1 || history.Items[0].Delivery != secretcap.DeliveryHandedOff {
		t.Fatal("cancelled response changed the committed delivery")
	}
}
