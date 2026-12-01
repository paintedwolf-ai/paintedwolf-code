// Package providerhttp supplies classified HTTP clients and bounded provider response
// decoding for discovery and completion transports.
package providerhttp

import (
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/httpclient"
)

func RequestClient() *http.Client {
	return ownTransport(httpclient.Streaming(egressclass.LLMProviderRequest))
}

func DiscoveryClient(timeout time.Duration) *http.Client {
	return ownTransport(httpclient.Bounded(egressclass.ProviderModelDiscovery, timeout))
}

// NewStreamingClient bounds connection setup without limiting body duration.
func NewStreamingClient(headerTimeout time.Duration) *http.Client {
	return ownTransport(httpclient.StreamingWithHeaderTimeout(egressclass.LLMProviderRequest, headerTimeout))
}

// Transport owns the connection pool of one provider client.
type Transport struct {
	*http.Transport
	retired atomic.Bool
}

func ownTransport(client *http.Client) *http.Client {
	client.Transport = &Transport{Transport: client.Transport.(*http.Transport)}
	return client
}

// Retire lets outstanding responses finish and drains the pool they return to.
func Retire(client *http.Client) {
	if client == nil {
		return
	}
	if pool, ok := client.Transport.(*Transport); ok {
		pool.retired.Store(true)
	}
	client.CloseIdleConnections()
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(req)
	if err != nil {
		t.drainRetired()
		return nil, err
	}
	resp.Body = &providerBody{ReadCloser: resp.Body, pool: t}
	return resp, nil
}

func (t *Transport) drainRetired() {
	if t.retired.Load() {
		t.CloseIdleConnections()
	}
}

type providerBody struct {
	io.ReadCloser
	pool *Transport
}

func (body *providerBody) Close() error {
	err := body.ReadCloser.Close()
	// A multiplexed socket active at retirement becomes idle after the last body.
	body.pool.drainRetired()
	return err
}
