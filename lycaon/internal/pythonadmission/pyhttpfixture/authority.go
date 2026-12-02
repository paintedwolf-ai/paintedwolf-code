// Package pyhttpfixture grants native HTTP access to exact test listeners.
package pyhttpfixture

import (
	"context"
	"crypto/x509"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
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

func TLS(receivers ...*httptest.Server) *outboundhttp.ClientTLS {
	roots := x509.NewCertPool()
	for _, r := range receivers {
		if cert := r.Certificate(); cert != nil {
			roots.AddCert(cert)
		}
	}
	return &outboundhttp.ClientTLS{Roots: roots}
}

func Authority(t *testing.T, receivers ...*httptest.Server) pythonadmission.HTTPAuthority {
	t.Helper()
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID, SessionID: t.Name(), ToolCallID: "fixture-request"}}
	for _, r := range receivers {
		tc.Local.LoopbackConnectGranted = true
		tc.Local.LoopbackConnectPorts = append(tc.Local.LoopbackConnectPorts, uint16(r.Listener.Addr().(*net.TCPAddr).Port))
	}
	release := confine.SetEgressResolver(func(_ context.Context, _ confine.EgressCommand, ep egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
		for _, r := range receivers {
			a := r.Listener.Addr().(*net.TCPAddr)
			if a.IP.String() == ep.Host && uint16(a.Port) == ep.Port {
				return true
			}
		}
		return false
	})
	t.Cleanup(func() { _ = release(context.Background()) })
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"http_request": true}}})
	return pythonadmission.HTTPAuthority{Deps: httpaction.Deps{Boundary: boundary}, Tool: tc, TLS: TLS(receivers...), BufferedLimit: 64 << 20, StreamLimit: 1 << 30}
}
