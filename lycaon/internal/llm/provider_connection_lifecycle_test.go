package llm

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Keep the server alive so only provider retirement can close the connection.
func TestRegistryClosePreservesActiveProviderResponseAndRetiresItsSocket(t *testing.T) {
	started, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, `{"choices":[{"message":{"content":"intact"},"finish_reason":"stop"}]}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			close(closed)
		}
	}
	server.Start()
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	p := openaicompat.New("fixture", server.URL, "", nil)
	reg := &Registry{}
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers: map[string]modelcall.Provider{"fixture": wrapProviderIfDebug(p)},
	}))
	done := make(chan error, 1)
	go func() {
		reply, err := p.Complete(t.Context(), modelcall.CompletionRequest{Model: "fixture"})
		if err == nil && reply.Content != "intact" {
			err = fmt.Errorf("content = %q", reply.Content)
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not reach loopback server")
	}
	testutil.FailErr(t, "close registry", reg.Close(t.Context()))
	close(release)
	select {
	case err := <-done:
		testutil.FailErr(t, "finish active request", err)
	case <-time.After(3 * time.Second):
		t.Fatal("active request did not finish")
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("retired provider retained idle socket")
	}
}
