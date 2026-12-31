package nativeproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/systemproxy"
	"github.com/lycaon/lycaon/internal/testutil"
)

func exchange(t *testing.T, input string, resolve func(*url.URL) (*url.URL, error)) Response {
	t.Helper()
	var output bytes.Buffer
	testutil.FailErr(t, "serve native proxy request", serve(strings.NewReader(input), &output, resolve))
	var result Response
	testutil.FailErr(t, "decode private response", json.Unmarshal(output.Bytes(), &result))
	return result
}

func TestPrivateResolutionBindsTargetAndKeepsProxyAuthentication(t *testing.T) {
	const target = "https://downloads.paintedwolf.ai/latest.json"
	for _, value := range []string{"", "http://user:password@proxy.example:3128"} {
		result := exchange(t, `{"format_version":1,"target":"`+target+`"}`, func(requested *url.URL) (*url.URL, error) {
			if requested.String() != target {
				t.Fatalf("target = %q", requested)
			}
			if value == "" {
				return nil, nil
			}
			return url.Parse(value)
		})
		if result.FormatVersion != 1 || result.Target != target || result.ErrorCode != "" {
			t.Fatalf("response = %+v", result)
		}
		if value == "" && result.ProxyURL != nil {
			t.Fatal("intentional direct policy was not null")
		}
		if value != "" && (result.ProxyURL == nil || *result.ProxyURL != value) {
			t.Fatal("private proxy authentication was lost")
		}
	}
}

func TestInvalidRequestsNeverResolveAndErrorsNeverExposeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		wantCode string
	}{
		{"malformed json", `{`, "invalid_request"},
		{"unsupported version", `{"format_version":2,"target":"https://example.com"}`, "invalid_request"},
		{"unknown field", `{"format_version":1,"target":"https://example.com","extra":true}`, "invalid_request"},
		{"trailing json", `{"format_version":1,"target":"https://example.com"} {}`, "invalid_request"},
		{"oversized request", strings.Repeat("x", maxRequestBytes+1), "invalid_request"},
		{"file scheme", `{"format_version":1,"target":"file:///etc/passwd"}`, "invalid_target"},
		{"target userinfo", `{"format_version":1,"target":"https://user:password@example.com"}`, "invalid_target"},
		{"target fragment", `{"format_version":1,"target":"https://example.com/#fragment"}`, "invalid_target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := exchange(t, tc.raw, func(*url.URL) (*url.URL, error) { t.Fatal("invalid request resolved"); return nil, nil })
			if result.ErrorCode != tc.wantCode || result.ProxyURL != nil {
				t.Fatalf("invalid response = %+v, want error_code=%q and nil proxy_url", result, tc.wantCode)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
	}{
		{"generic resolution failure", errors.New("private password value"), "proxy_resolution_failed"},
		{"automatic proxy unsupported", &systemproxy.Unsupported{Source: systemproxy.SourceKIO, Mechanism: "proxy auto-configuration"}, "automatic_proxy_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rawOutput bytes.Buffer
			testutil.FailErr(t, "serve native proxy failure", serve(
				strings.NewReader(`{"format_version":1,"target":"https://example.com"}`),
				&rawOutput,
				func(*url.URL) (*url.URL, error) { return nil, tc.err },
			))
			if strings.Contains(rawOutput.String(), "password") {
				t.Fatalf("failure response leaked private detail: %s", rawOutput.String())
			}
			var result Response
			testutil.FailErr(t, "decode failure response", json.Unmarshal(rawOutput.Bytes(), &result))
			if result.FormatVersion != 1 || result.Target != "https://example.com" || result.ErrorCode != tc.wantCode || result.ProxyURL != nil {
				t.Fatalf("failure = %+v, want format_version=1 target=https://example.com error_code=%q proxy_url=nil", result, tc.wantCode)
			}
		})
	}

	t.Run("oversized proxy endpoint", func(t *testing.T) {
		huge := &url.URL{Scheme: "http", Host: "proxy.example:3128", Path: "/" + strings.Repeat("a", maxProxyBytes)}
		result := exchange(t, `{"format_version":1,"target":"https://example.com"}`, func(*url.URL) (*url.URL, error) {
			return huge, nil
		})
		if result.ErrorCode != "proxy_endpoint_too_large" || result.ProxyURL != nil {
			t.Fatalf("oversized proxy response = %+v, want error_code=proxy_endpoint_too_large and nil proxy_url", result)
		}
	})
}
