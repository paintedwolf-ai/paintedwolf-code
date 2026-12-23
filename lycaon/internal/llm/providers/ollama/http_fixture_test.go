package ollama

import (
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"net/http"
	"time"
)

func responseHeaderTimeoutOf(client *http.Client) time.Duration {
	if client == nil || client.Transport == nil {
		return 0
	}
	tr, ok := client.Transport.(*providerhttp.Transport)
	if !ok {
		return 0
	}
	return tr.DefaultHeaderTimeout()
}
