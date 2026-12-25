package mcp

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// recordingRT captures the headers the transport actually put on the wire.
type recordingRT struct{ last http.Header }

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.last = req.Header.Clone()
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
}

func TestProviderCredentialsReachOnlyTheOriginOfItsEndpoint(t *testing.T) {
	const secret = "key-secret"
	configured := MCPProviderEntry{ID: "remote", URL: "https://good.example/mcp"}
	credentials := map[string]struct {
		entry  MCPProviderEntry
		bearer string
		header string
	}{
		"oauth":       {entry: configured, bearer: secret, header: "Authorization"},
		"bearer":      {entry: withCredential(configured, CredentialWireBearer, ""), header: "Authorization"},
		"token_token": {entry: withCredential(configured, CredentialWireTokenToken, ""), header: "Authorization"},
		"header":      {entry: withCredential(configured, CredentialWireHeader, "X-Provider-Key"), header: "X-Provider-Key"},
		"custom":      {entry: MCPProviderEntry{ID: "remote", URL: configured.URL, Headers: map[string]string{"X-Custom": secret}}, header: "X-Custom"},
	}
	destinations := map[string]bool{
		"https://good.example/mcp":        true,
		"https://GOOD.example:443/other":  true,
		"http://good.example/mcp":         false,
		"http://good.example:443/mcp":     false,
		"https://good.example:8443/mcp":   false,
		"https://sub.good.example/mcp":    false,
		"https://attacker.example/mcp":    false,
		"https://good.example.attacker/x": false,
	}
	for name, credential := range credentials {
		t.Run(name, func(t *testing.T) {
			endpoint, err := url.Parse(credential.entry.URL)
			testutil.FailErr(t, "parse endpoint", err)
			rec := &recordingRT{}
			client := httpClientWithAuth(&http.Client{Transport: rec}, HTTPAuthHeaders(credential.entry), credential.bearer, endpoint, nil)
			for destination, belongs := range destinations {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, destination, nil)
				testutil.FailErr(t, "build request", err)
				resp, err := client.Do(req)
				testutil.FailErr(t, "send request", err)
				_ = resp.Body.Close()
				if sent := rec.last.Get(credential.header) != ""; sent != belongs {
					t.Errorf("%s: credential sent = %t, want %t", destination, sent, belongs)
				}
			}
		})
	}
}

func TestProviderCredentialsFollowTheirHostToHTTPS(t *testing.T) {
	endpoint, err := url.Parse("http://good.example/mcp")
	testutil.FailErr(t, "parse endpoint", err)
	rec := &recordingRT{}
	client := httpClientWithAuth(&http.Client{Transport: rec}, nil, "key-secret", endpoint, nil)
	for destination, belongs := range map[string]bool{
		"http://good.example/mcp":       true,
		"https://good.example/mcp":      true,
		"https://good.example:8443/mcp": false,
		"https://other.example/mcp":     false,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, destination, nil)
		testutil.FailErr(t, "build request", err)
		resp, err := client.Do(req)
		testutil.FailErr(t, "send request", err)
		_ = resp.Body.Close()
		if sent := rec.last.Get("Authorization") != ""; sent != belongs {
			t.Errorf("%s: credential sent = %t, want %t", destination, sent, belongs)
		}
	}
}

func withCredential(entry MCPProviderEntry, wire CredentialWire, header string) MCPProviderEntry {
	entry.Token = "key-secret"
	entry.CredentialWire = string(wire)
	entry.CredentialHeader = header
	return entry
}
