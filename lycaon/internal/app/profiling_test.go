package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuthenticatedProfileHandlerRequiresBearerToken(t *testing.T) {
	handler := authenticatedProfileHandler("profile-secret")

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	req.Header.Set("Authorization", "Bearer profile-secret")
	authorized := httptest.NewRecorder()
	handler.ServeHTTP(authorized, req)
	if authorized.Code != http.StatusOK {
		t.Fatalf("authorized status = %d body=%s", authorized.Code, authorized.Body.String())
	}
}

func TestProfileServerRejectsNonLoopbackAndHostnames(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:6060", "localhost:6060", "example.com:6060"} {
		t.Run(addr, func(t *testing.T) {
			t.Setenv(profileAddrEnv, addr)
			app := &ServeApp{APIToken: "profile-secret", resources: newRuntimeResources()}
			t.Cleanup(func() {
				if err := app.Close(); err != nil {
					t.Errorf("close profile fixture: %v", err)
				}
			})
			err := app.startProfileServer(t.Context())
			if err == nil || !strings.Contains(err.Error(), "loopback IP") {
				t.Fatalf("startProfileServer(%q) = %v, want loopback rejection", addr, err)
			}
		})
	}
}

func TestProfileServerLifecycleUsesOwnedListener(t *testing.T) {
	t.Setenv(profileAddrEnv, "127.0.0.1:0")
	app := &ServeApp{APIToken: "profile-secret", resources: newRuntimeResources()}
	if err := app.startProfileServer(t.Context()); err != nil {
		t.Fatalf("start profile server: %v", err)
	}
	if app.resources.profileServer == nil {
		t.Fatal("profile server was not tracked")
	}
	if err := app.Close(); err != nil {
		t.Fatalf("close profile server: %v", err)
	}
}

// C11 L2: Every profiling endpoint refuses requests without a bearer token or
// with a wrong token (401), while an authenticated request succeeds.
func TestLocalProcessEscapeL2_ProfilingEndpointsRequireBearerToken(t *testing.T) {
	t.Parallel()
	const token = "escape-suite-pprof-token"
	handler := authenticatedProfileHandler(token)

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/debug/pprof/"},
		{http.MethodGet, "/debug/pprof/cmdline"},
		{http.MethodGet, "/debug/pprof/profile?seconds=1"},
		{http.MethodGet, "/debug/pprof/symbol"},
		{http.MethodPost, "/debug/pprof/symbol"},
		{http.MethodGet, "/debug/pprof/trace?seconds=1"},
	}

	for _, ep := range endpoints {
		for _, authCase := range []struct {
			name   string
			header string
		}{
			{name: "missing_token", header: ""},
			{name: "wrong_token", header: "Bearer wrong-pprof-token"},
		} {
			req := httptest.NewRequestWithContext(t.Context(), ep.method, ep.path, nil)
			if authCase.header != "" {
				req.Header.Set("Authorization", authCase.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s [%s]: status = %d, want 401", ep.method, ep.path, authCase.name, rec.Code)
			}
		}
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /debug/pprof/ = %d, want 200", rec.Code)
	}
}
