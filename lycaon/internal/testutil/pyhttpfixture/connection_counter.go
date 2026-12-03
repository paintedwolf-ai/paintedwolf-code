package pyhttpfixture

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

// CountConnections listens for TCP connections but closes each one before the
// HTTP server can read a request line or headers.
func CountConnections(count *atomic.Int32) *httptest.Server {
	server := httptest.NewUnstartedServer(nil)
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			count.Add(1)
			_ = conn.Close()
		}
	}
	server.Start()
	return server
}
