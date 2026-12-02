package outboundhttp

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A pause in a caller must not consume a server's idle budget, including when
// HTTP/2 has filled its receive window and the connection read loop goes quiet.
func TestStreamIdleMeasuresOnlyWaitsForResponseBytes(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, stall := range []bool{false, true} {
			t.Run(fmt.Sprintf("HTTP%d/stall=%v", version, stall), func(t *testing.T) {
				t.Parallel()
				disconnected := make(chan struct{})
				chunk := bytes.Repeat([]byte("x"), 64<<10)
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.ProtoMajor != version {
						t.Errorf("negotiated HTTP/%d, wanted HTTP/%d", r.ProtoMajor, version)
					}
					for range 512 {
						if _, err := w.Write(chunk); err != nil {
							close(disconnected)
							return
						}
						if stall {
							w.(http.Flusher).Flush()
							<-r.Context().Done()
							return
						}
					}
				}))
				server.EnableHTTP2 = version == 2
				server.StartTLS()
				defer server.Close()
				in := streamRequest(server)
				trust := x509.NewCertPool()
				trust.AddCert(server.Certificate())
				in.TLS = &ClientTLS{Roots: trust}
				in.MaxBodyBytes = 32 << 20
				in.Timeout = time.Second
				in.StreamBody = func(head ResponseHead, body io.Reader) error {
					if !strings.HasPrefix(head.StatusLine, fmt.Sprintf("HTTP/%d.", version)) {
						return errors.New("response head has wrong protocol")
					}
					if _, err := io.ReadFull(body, make([]byte, 32<<10)); err != nil {
						return err
					}
					if !stall {
						// While reads are paused, the HTTP/2 receive window or
						// TCP buffer fills and the server remains connected.
						select {
						case <-disconnected:
							return errors.New("sender disconnected during the consumer pause")
						case <-time.After(2500 * time.Millisecond):
						}
					}
					_, err := io.Copy(io.Discard, body)
					return err
				}
				start := time.Now()
				res, err := Do(t.Context(), in)
				if stall {
					if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) < time.Second || time.Since(start) > 2*time.Second {
						t.Fatalf("idle error after %s: %v", time.Since(start), err)
					}
				} else if err != nil || !res.BodyComplete || res.Bytes != 32<<20 {
					t.Fatalf("slow reader got %d bytes, complete %t, error %v", res.Bytes, res.BodyComplete, err)
				}
			})
		}
	}
}
