package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOpenRouterProfileDeclaresKeyProbe(t *testing.T) {
	profile := OpenRouterProfile()
	if profile.AuthProbePath != "/key" {
		t.Fatalf("OpenRouterProfile().AuthProbePath = %q, want /key", profile.AuthProbePath)
	}
}

func TestProbeCredentialOpenRouterCases(t *testing.T) {
	const (
		validToken      = "sk-or-valid-token"
		sensitiveMarker = "acct-secret-label-998877"
	)

	t.Run("accepted token with valid data envelope succeeds", func(t *testing.T) {
		var gotMethod, gotPath, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"label":"` + sensitiveMarker + `","usage":12.34,"limit":50}}`))
		}))
		defer srv.Close()

		err := ProbeCredential(t.Context(), "openrouter", srv.URL+"/v1/", validToken, srv.Client(), OpenRouterProfile())
		testutil.FailErr(t, "ProbeCredential valid", err)
		if gotMethod != http.MethodGet || gotPath != "/v1/key" {
			t.Fatalf("probe request = %s %s, want GET /v1/key", gotMethod, gotPath)
		}
		if gotAuth != "Bearer "+validToken {
			t.Fatalf("Authorization = %q, want Bearer %s", gotAuth, validToken)
		}
	})

	t.Run("401 returns credential rejection without leaking response body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"` + sensitiveMarker + `"}}`))
		}))
		defer srv.Close()

		err := ProbeCredential(t.Context(), "openrouter", srv.URL+"/v1", "bad-token", srv.Client(), OpenRouterProfile())
		rejected, ok := failure.AsProviderCredentialRejected(err)
		if !ok {
			t.Fatalf("err = %T (%v), want ProviderCredentialRejectedError", err, err)
		}
		if rejected.Status != http.StatusUnauthorized {
			t.Fatalf("rejected.Status = %d, want 401", rejected.Status)
		}
		if strings.Contains(err.Error(), sensitiveMarker) {
			t.Fatalf("error leaked response body: %q", err.Error())
		}
	})

	t.Run("429 returns rate limited distinct from rejection", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"` + sensitiveMarker + `"}}`))
		}))
		defer srv.Close()

		err := ProbeCredential(t.Context(), "openrouter", srv.URL+"/v1", validToken, srv.Client(), OpenRouterProfile())
		if _, ok := failure.AsProviderCredentialRejected(err); ok {
			t.Fatalf("429 misclassified as credential rejection: %v", err)
		}
		if _, ok := failure.AsProviderRateLimited(err); !ok {
			t.Fatalf("err = %T (%v), want ProviderRateLimitedError", err, err)
		}
		if strings.Contains(err.Error(), sensitiveMarker) {
			t.Fatalf("error leaked response body: %q", err.Error())
		}
	})

	t.Run("5xx returns server error distinct from rejection", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"` + sensitiveMarker + `"}}`))
		}))
		defer srv.Close()

		err := ProbeCredential(t.Context(), "openrouter", srv.URL+"/v1", validToken, srv.Client(), OpenRouterProfile())
		if _, ok := failure.AsProviderCredentialRejected(err); ok {
			t.Fatalf("502 misclassified as credential rejection: %v", err)
		}
		if _, ok := failure.AsProviderServer(err); !ok {
			t.Fatalf("err = %T (%v), want ProviderServerError", err, err)
		}
		if strings.Contains(err.Error(), sensitiveMarker) {
			t.Fatalf("error leaked response body: %q", err.Error())
		}
	})

	t.Run("timeout preserves unreachable error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		err := ProbeCredential(ctx, "openrouter", srv.URL+"/v1", validToken, srv.Client(), OpenRouterProfile())
		if !httpclient.Unreachable(err) {
			t.Fatalf("timeout err = %T (%v), want httpclient.Unreachable", err, err)
		}
		if _, ok := failure.AsProviderCredentialRejected(err); ok {
			t.Fatalf("timeout misclassified as credential rejection: %v", err)
		}
	})

	t.Run("invalid success envelopes are rejected without leaking body", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"empty object", `{}`},
			{"null data", `{"data":null}`},
			{"array data", `{"data":["` + sensitiveMarker + `"]}`},
			{"string data", `{"data":"` + sensitiveMarker + `"}`},
			{"html body", `<html><body>` + sensitiveMarker + `</body></html>`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				err := ProbeCredential(t.Context(), "openrouter", srv.URL+"/v1", validToken, srv.Client(), OpenRouterProfile())
				if err == nil {
					t.Fatalf("invalid envelope %q unexpectedly succeeded", tc.name)
				}
				if _, ok := failure.AsProviderCredentialRejected(err); ok {
					t.Fatalf("invalid envelope misclassified as credential rejection: %v", err)
				}
				if strings.Contains(err.Error(), sensitiveMarker) {
					t.Fatalf("error leaked response body: %q", err.Error())
				}
			})
		}
	})

	t.Run("profile without AuthProbePath is a no-op", func(t *testing.T) {
		called := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		err := ProbeCredential(t.Context(), "openai", srv.URL+"/v1", "key", srv.Client(), OpenAIProfile())
		testutil.FailErr(t, "ProbeCredential no-op", err)
		if called {
			t.Fatal("ProbeCredential called server when AuthProbePath was empty")
		}
	})
}
