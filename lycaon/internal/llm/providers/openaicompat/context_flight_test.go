package openaicompat

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

// heldContextEndpoint answers the context probe once it is released.
type heldContextEndpoint struct {
	probes    int
	withdrawn bool
	release   chan struct{}
}

func (e *heldContextEndpoint) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/props") {
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
	}
	e.probes++
	select {
	case <-r.Context().Done():
		e.withdrawn = true
		return nil, r.Context().Err()
	case <-e.release:
	}
	body := io.NopCloser(strings.NewReader(`{"default_generation_settings":{"n_ctx":32768}}`))
	return &http.Response{StatusCode: http.StatusOK, Body: body, Request: r}, nil
}

func heldContextProvider(t *testing.T) (*Provider, *heldContextEndpoint) {
	endpoint := &heldContextEndpoint{release: make(chan struct{})}
	p := newFixtureProvider(t, "local", "http://local.test/v1", "", []modelinfo.Entry{{ID: "m"}}).WithProfile(providerprofile.LocalInference(providerprofile.OpenAI()))
	p.streamClient = &http.Client{Transport: endpoint}
	return p, endpoint
}

func TestColdContextWaitersKeepIndependentCancellationAndOverflow(t *testing.T) {
	for _, last := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel_last_", last), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, endpoint := heldContextProvider(t)
				a, stopA := context.WithCancel(t.Context())
				defer stopA()
				b, stopB := context.WithCancel(t.Context())
				defer stopB()
				first, second := make(chan int, 1), make(chan int, 1)
				go func() { first <- p.ContextLimit(a, "m") }()
				go func() { second <- p.ContextLimit(b, "m") }()
				synctest.Wait()
				if endpoint.probes != 1 {
					t.Fatalf("two callers sent %d probes, want 1", endpoint.probes)
				}
				stopA()
				if window := <-first; window != 0 {
					t.Fatalf("canceled caller received window %d", window)
				}
				if endpoint.withdrawn {
					t.Fatal("one caller leaving withdrew the other's probe")
				}
				if last {
					stopB()
					<-second
					if !endpoint.withdrawn {
						t.Fatal("the probe outlived its last caller")
					}
					if fact, ok := p.lookupContextFact("m"); ok && fact.Probed {
						t.Fatal("canceled discovery was cached")
					}
					return
				}
				p.RecordContextWindow("m", 4096, "observed overflow", true)
				close(endpoint.release)
				if window := <-second; window != 4096 {
					t.Fatalf("late probe replaced overflow: %d", window)
				}
			})
		})
	}
}

func TestContextWindowOfAReplacedEndpointIsNotKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, endpoint := heldContextProvider(t)
		window := make(chan int, 1)
		go func() { window <- p.ContextLimit(t.Context(), "m") }()
		synctest.Wait()
		p.WithEndpoint("http://other.test/v1", "")
		close(endpoint.release)
		if got := <-window; got != 0 {
			t.Fatalf("the replaced endpoint's window %d was returned", got)
		}
		if fact, ok := p.lookupContextFact("m"); ok {
			t.Fatalf("the replaced endpoint's window was kept: %+v", fact)
		}
		if limit := p.ContextLimit(t.Context(), "m"); limit != 32768 || endpoint.probes != 2 {
			t.Fatalf("new endpoint limit = %d after %d probes", limit, endpoint.probes)
		}
	})
}
