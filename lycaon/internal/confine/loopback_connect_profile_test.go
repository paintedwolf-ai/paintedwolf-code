package confine_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
)

func TestLoopbackConnectBoundaryIsIndependent(t *testing.T) {
	t.Parallel()
	boundary := confine.BoundaryOf(&confine.Confinement{Network: confine.NetworkProxyOnly, LoopbackConnect: true})
	if !boundary.LoopbackConnect || boundary.LocalListen {
		t.Fatalf("boundary axes collapsed: %+v", boundary)
	}
}

func TestBrowserBoundaryCarriesLocalNetworkAxes(t *testing.T) {
	t.Parallel()
	floorC := confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkDeny,
		Browser: true, LoopbackConnect: true,
	}
	b := confine.BoundaryOf(&floorC)
	if !b.LoopbackConnect || !b.LocalListen {
		t.Fatalf("browser boundary = %+v", b)
	}
}

func TestBrowserConfinementKeepsANarrowedRequest(t *testing.T) {
	admissiontest.Enable(t)
	c, ok := confine.BrowserConfinement(confine.Request{
		Roots:                []string{t.TempDir()},
		LoopbackConnect:      true,
		LoopbackConnectPorts: []uint16{3000},
	})
	if !ok || c == nil {
		t.Skip("confinement unavailable on this platform")
	}
	if !c.LoopbackConnect || len(c.LoopbackConnectPorts) != 1 || c.LoopbackConnectPorts[0] != 3000 {
		t.Fatalf("browser confinement dropped the reviewed ports: %+v", c.LoopbackConnectPorts)
	}
}

func TestBoundaryComposedLocalNetworkGrantRunsServerAndClient(t *testing.T) {
	self := requireLiveBoundary(t)
	python := requirePython(t)
	c := confine.Confinement{
		Roots: []string{t.TempDir()}, Network: confine.NetworkDeny,
		LocalListen: true, LoopbackConnect: true,
	}
	const probe = `
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(('127.0.0.1', 0))
port = s.getsockname()[1]
c = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
c.sendto(b'ping', ('127.0.0.1', port))
data, _ = s.recvfrom(16)
print(data.decode())
`
	code, out := confinedRun(t, self, c, python, "-c", probe)
	if code != 0 || !strings.Contains(out, "ping") {
		t.Fatalf("composed local grant failed: exit=%d out=%q", code, out)
	}
}
