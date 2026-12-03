//go:build linux

package confine_test

import (
	"context"
	"log/slog"
	"net"
	"testing"

	"github.com/lycaon/lycaon/internal/app/processes"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

type serviceCleanups map[string]func(context.Context) error

func (s serviceCleanups) Track(name string, _ int, release func(context.Context) error) {
	s[name] = release
}

func TestLinuxCommandServicesSurviveInitiallyUnavailableBoundary(t *testing.T) {
	root := t.TempDir()
	services := serviceCleanups{}
	runtime := processes.New(slog.Default(), services)
	t.Cleanup(func() {
		for name, release := range services {
			testutil.FailErr(t, "release "+name, release(context.Background()))
		}
	})
	t.Run("boot", func(t *testing.T) {
		confine.CacheUnavailableBoundaryForTest(t)
		if confine.Available() {
			t.Fatal("expected an unavailable boundary at boot")
		}
		testutil.FailErr(t, "start egress", runtime.StartEgress(root))
		testutil.FailErr(t, "start refusal watch", runtime.StartRefusalWatch(t.Context(), root))
	})

	self := requireLinuxSandbox(t)
	var http, socks string
	for i := 0; i < 2; i++ {
		if !confine.Available() {
			t.Fatal("recovered boundary unavailable")
		}
		box, lease := proxyConfinement(t, root)
		if i == 1 && (box.ProxyAddr != http || box.SocksProxyAddr != socks) {
			t.Fatalf("broker addresses changed from %s, %s to %s, %s", http, socks, box.ProxyAddr, box.SocksProxyAddr)
		}
		http, socks = box.ProxyAddr, box.SocksProxyAddr
		status, out := linuxConfinedRun(t, self, *box, nil, "/bin/echo", "ready")
		if status.ExitStatus() != 0 || out != "ready\n" || lease.Refusals().Witness != confine.WitnessIncomplete {
			t.Fatalf("recovered command: status=%v output=%q refusals=%+v", status, out, lease.Refusals())
		}
		lease.Close(t.Context())
	}
	for _, name := range []string{"refusal-watch", "egress-broker"} {
		release := services[name]
		if release == nil {
			t.Fatalf("missing cleanup for %s", name)
		}
		testutil.FailErr(t, "stop "+name, release(t.Context()))
		delete(services, name)
	}
	for _, addr := range []string{http, socks} {
		listener, err := net.Listen("tcp", addr)
		testutil.FailErr(t, "rebind stopped broker port", err)
		testutil.FailErr(t, "close rebound port", listener.Close())
	}
}
