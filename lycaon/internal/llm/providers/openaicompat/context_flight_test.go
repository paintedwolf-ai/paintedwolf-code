package openaicompat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

func TestColdContextWaitersKeepIndependentCancellationAndOverflow(t *testing.T) {
	for _, last := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel_last_", last), func(t *testing.T) {
			var calls atomic.Int32
			started := make(chan struct{})
			allow := make(chan struct{})
			withdrawn := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/props" {
					http.NotFound(w, r)
					return
				}
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-r.Context().Done():
					close(withdrawn)
					return
				case <-allow:
				}
				fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":32768}}`)
			}))
			defer srv.Close()
			p := newFixtureProvider(t, "local", srv.URL+"/v1", "", []modelinfo.Entry{{ID: "m"}}).WithProfile(providerprofile.LocalInference(providerprofile.OpenAI()))
			a, stopA := context.WithCancel(t.Context())
			defer stopA()
			b, stopB := context.WithCancel(t.Context())
			defer stopB()
			first, second := make(chan int, 1), make(chan int, 1)
			go func() { first <- p.ContextLimit(a, "m") }()
			<-started
			go func() { second <- p.ContextLimit(b, "m") }()
			deadline := time.Now().Add(time.Second)
			for {
				p.contextState.mu.Lock()
				f := p.contextState.flights["m"]
				both := f != nil && f.waiters == 2
				p.contextState.mu.Unlock()
				if both {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("second waiter not admitted")
				}
				runtime.Gosched()
			}
			stopA()
			if <-first != 0 {
				t.Fatal("canceled fit received context")
			}
			if last {
				stopB()
				<-second
				select {
				case <-withdrawn:
				case <-time.After(time.Second):
					t.Fatal("metadata request outlived its final waiter")
				}
				if f, ok := p.lookupContextFact("m"); ok && f.Probed {
					t.Fatal("canceled discovery was cached")
				}
			} else {
				p.RecordContextWindow("m", 4096, "observed overflow", true)
				close(allow)
				if n := <-second; n != 4096 {
					t.Fatalf("late probe replaced overflow: %d", n)
				}
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("physical probes=%d", n)
			}
		})
	}
}
