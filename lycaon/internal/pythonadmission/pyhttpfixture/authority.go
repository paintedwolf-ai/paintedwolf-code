// Package pyhttpfixture grants native HTTP access to exact test listeners.
package pyhttpfixture

import (
	"crypto/x509"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

func Authority(t *testing.T, receivers ...*httptest.Server) pythonadmission.HTTPAuthority {
	t.Helper()
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID, SessionID: t.Name(), ToolCallID: "fixture-request"}}
	roots := x509.NewCertPool()
	for _, r := range receivers {
		tc.Local.LoopbackConnectGranted = true
		tc.Local.LoopbackConnectPorts = append(tc.Local.LoopbackConnectPorts, uint16(r.Listener.Addr().(*net.TCPAddr).Port))
		if cert := r.Certificate(); cert != nil {
			roots.AddCert(cert)
		}
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"http_request": true}}})
	return pythonadmission.HTTPAuthority{Deps: httpaction.Deps{Boundary: boundary}, Tool: tc, TLS: &outboundhttp.ClientTLS{Roots: roots}, BufferedLimit: 64 << 20, StreamLimit: 1 << 30}
}
