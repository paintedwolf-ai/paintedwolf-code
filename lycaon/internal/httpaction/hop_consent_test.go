package httpaction

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/httpcookies"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// Approving a cookie's disclosure to a recipient is consent to the connection
// that carries it, under the same recipient identity, overrides included;
// withholding the cookie consents to nothing.
func TestCookieApprovalConsentsToItsConnection(t *testing.T) {
	confine.SetEgressPosture(confine.PostureAsk)
	t.Cleanup(func() { confine.SetEgressPosture(confine.PostureObserve); restoreResolver() })
	target, err := url.Parse("https://issuer.example/api")
	testutil.FailErr(t, "parse target", err)
	spec := requestSpec{target: target, method: http.MethodGet, hostHeader: "other.example"}
	hop := outboundhttp.HopRequest{URL: target, Method: http.MethodGet, HostHeader: spec.hostHeader}

	for i, decision := range []secretmatch.Decision{secretmatch.SendUnchanged, secretmatch.Withhold} {
		store := httpcookies.New(nil)
		store.SetCookies(target, []*http.Cookie{{Name: "session", Value: secretShapedCookie, Path: "/"}})
		jar := &secretcap.CookieJar{Name: "jar", Reference: "secret://cookie-jar", Store: store}
		// The exchange records each allowed review's recipient at the ask.
		deps := Deps{SecretMatcher: testSecretMatcher(t), SecretAsk: recordReviewedRecipient(func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
			return secretmatch.Resolution{Decision: decision}, nil
		})}
		ctx := hitl.WithStopContext(egressgate.WithReviewedRecipients(t.Context()), t.Context())
		beforeHop, err := frontendJarCookieDelivery(ctx, deps, spec, tools.ToolContext{}, testFrontendJar{jar.Store})
		testutil.FailErr(t, "prepare cookies", err)
		testutil.FailErr(t, "cookie review", beforeHop(ctx, hop))

		var consented []bool
		confine.SetEgressResolver(func(ctx context.Context, _ confine.EgressCommand, ep egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
			consented = append(consented, egressgate.RequestConsented(ctx, ep.Host, ep.Port))
			return true
		})
		command := confine.EgressCommand{SessionID: "cookie-consent", ToolCallID: []string{"sent", "withheld"}[i]}
		recipientID, _ := requestDestination(spec.forHop(hop))
		testutil.FailErr(t, "admit hop", admitHopRoute(egressgate.WithAttribution(ctx, command), target, http.MethodGet, nil, recipientID))
		confine.ForgetEgressAction(command.SessionID, command.ToolCallID)
		want := decision == secretmatch.SendUnchanged
		if len(consented) != 1 || consented[0] != want {
			t.Fatalf("%v: connection consent %v, want %v", decision, consented, want)
		}
	}
}

func TestSecondHopAdmissionFailureStaysOutsideTransport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fault   error
		refusal bool
	}{
		{"untyped refresh failure", errors.New("refresh unavailable"), false},
		{"invalid jar argument", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid}, false},
		{"policy refusal", &toolrejection.ToolReject{Code: policycode.HttpRequestCookieJarFailed}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				http.Redirect(w, r, "/next", http.StatusFound)
			}))
			defer receiver.Close()
			u, err := url.Parse(receiver.URL)
			testutil.FailErr(t, "parse test recipient", err)
			spec := requestSpec{target: u, method: "GET", redirects: "safe"}
			out := outboundRequest{url: receiver.URL, beforeCookieHop: func(_ context.Context, hop outboundhttp.HopRequest) error {
				if hop.URL.Path == "/next" {
					return tc.fault
				}
				return nil
			}}
			resp, _, err := send(t.Context(), Deps{}, tools.ToolContext{}, spec, out, nil, nil, secretcap.TokenJarRequest{}, func(netip.Addr, uint16) bool { return true }, outboundhttp.TimeLimit{}, ExchangeOptions{})
			if !errors.Is(err, tc.fault) {
				t.Fatalf("wrong failure at second admission: %v", err)
			}
			failure := classifySendFailure(err, sendReject(t.Context(), err), resp)
			var hop *HopRefusal
			var transport *TransportFailure
			var progress *outboundhttp.ExchangeError
			if errors.As(failure, &transport) || errors.As(failure, &hop) != tc.refusal || !errors.As(failure, &progress) || progress.RequestsStarted != 1 || hits.Load() != 1 {
				t.Fatal("second hop lost authority classification or transfer progress")
			}
		})
	}
}
