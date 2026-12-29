package confine_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
)

// A granted profile lets a confined command actually bind (syscall probe).
func TestBoundaryListenGrantAllowsBind(t *testing.T) {
	self := requireLiveBoundary(t)
	python := requirePython(t)
	c := confine.Confinement{
		Roots: []string{t.TempDir()}, Network: confine.NetworkDeny,
		LocalListen: true,
	}
	const bindLoopback = `
import socket, sys
s = socket.socket()
try:
    s.bind(('127.0.0.1', 0))
    s.listen(1)
    print('BOUND', s.getsockname()[1])
except OSError as e:
    print('DENIED', e); sys.exit(1)
`
	code, out := confinedRun(t, self, c, python, "-c", bindLoopback)
	if code != 0 || !strings.Contains(out, "BOUND") {
		t.Fatalf("granted profile must bind a loopback listener: exit=%d out=%q", code, out)
	}
}

// The boundary fact reports listener authority for granted profiles.
func TestBoundaryLocalListenFact(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		c    confine.Confinement
		want bool
	}{
		{"proxy-ungranted", confine.Confinement{Network: confine.NetworkProxyOnly}, false},
		{"proxy-granted", confine.Confinement{Network: confine.NetworkProxyOnly, LocalListen: true}, true},
		{"direct-ip", confine.Confinement{Network: confine.NetworkDirectIP}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := confine.BoundaryOf(&tc.c).LocalListen; got != tc.want {
				t.Fatalf("LocalListen=%v want %v", got, tc.want)
			}
		})
	}
}
