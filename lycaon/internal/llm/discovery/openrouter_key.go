package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
)

// ProbeCredential validates credentials against a profile's authenticated probe
// endpoint (such as OpenRouter GET /key) without retaining or logging account metadata.
func ProbeCredential(
	ctx context.Context,
	providerID, baseURL, apiKey string,
	client *http.Client,
	profile Profile,
) error {
	probePath := strings.TrimSpace(profile.AuthProbePath)
	if probePath == "" {
		return nil
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return fmt.Errorf("base_url required")
	}
	if !strings.HasPrefix(probePath, "/") {
		probePath = "/" + probePath
	}
	if client == nil {
		client = providerhttp.DiscoveryClient(httpclient.DiscoveryTimeout)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+probePath, nil)
	if err != nil {
		return err
	}
	if token := strings.TrimSpace(apiKey); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		switch {
		case resp.StatusCode == http.StatusUnauthorized:
			return &failure.ProviderCredentialRejectedError{
				ProviderID: providerID,
				Status:     resp.StatusCode,
			}
		case resp.StatusCode == http.StatusTooManyRequests:
			return &failure.ProviderRateLimitedError{
				ProviderID: providerID,
				Status:     resp.StatusCode,
			}
		case resp.StatusCode >= http.StatusInternalServerError && resp.StatusCode <= 599:
			return &failure.ProviderServerError{
				ProviderID: providerID,
				Status:     resp.StatusCode,
			}
		default:
			return fmt.Errorf("credential probe HTTP %d", resp.StatusCode)
		}
	}

	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := providerhttp.DecodeCredentialResponse("credential probe", resp, &envelope); err != nil {
		return fmt.Errorf("credential probe returned an invalid response envelope")
	}
	if envelope.Data == nil {
		return fmt.Errorf("credential probe returned an invalid response envelope")
	}
	return nil
}
