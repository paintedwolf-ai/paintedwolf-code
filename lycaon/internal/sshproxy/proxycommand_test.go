package sshproxy_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/githelper"
	"github.com/lycaon/lycaon/internal/sshproxy"
)

// socksRoute selects the SOCKS route; a managed socket in the caller's
// environment would take precedence.
func socksRoute(t *testing.T, address string) {
	t.Helper()
	t.Setenv(githelper.SSHSocketEnv, "")
	t.Setenv("LYCAON_SOCKS_PROXY", address)
	t.Setenv("LYCAON_PROXY_TOKEN", "tok")
}

func requireRefusal(t *testing.T, host, port, want string) {
	t.Helper()
	err := sshproxy.RunProxyCommand(context.Background(), host, port)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("destination %q:%q = %v, want %q", host, port, err, want)
	}
}

func TestProxyCommandRequiresEnv(t *testing.T) {
	socksRoute(t, "")
	requireRefusal(t, "example.com", "22", "mediated ssh env missing")
}

func TestProxyCommandRequiresHostPort(t *testing.T) {
	socksRoute(t, "127.0.0.1:1")
	requireRefusal(t, "", "22", "requires host and port")
	requireRefusal(t, "example.com", "", "requires host and port")
}

func TestProxyCommandRejectsInvalidDestination(t *testing.T) {
	socksRoute(t, "127.0.0.1:1")
	for _, tc := range []struct{ host, port, want string }{
		{"bad\nhost", "22", "invalid host"},
		{"example.com", "0", "invalid port"},
		{"example.com", "65536", "invalid port"},
		{"example.com", "-1", "invalid port"},
	} {
		requireRefusal(t, tc.host, tc.port, tc.want)
	}
}
