//go:build linux

package egressproxy_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/launchbroker"
)

func TestBrokerProtectedPeerFailClosedAndAllow(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	clientBroker := os.NewFile(uintptr(pair[0]), "client-broker")
	serverBroker := os.NewFile(uintptr(pair[1]), "server-broker")
	defer func() { _ = clientBroker.Close() }()
	defer func() { _ = serverBroker.Close() }()

	allowMatch := make(chan bool, 2)
	allowMatch <- true
	allowMatch <- false
	close(allowMatch)

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		payload := make([]byte, launchbroker.MaxRequest+1)
		control := make([]byte, launchbroker.ControlSpace())
		for matched := range allowMatch {
			n, oobn, _, _, err := unix.Recvmsg(int(serverBroker.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
			if err != nil {
				return
			}
			req, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
			if err != nil {
				return
			}
			reply := launchbroker.PeerMatch{Matched: matched}
			if matched {
				reply.PID = 27117
				reply.Handle = req.PeerQuery.Handles[0]
			}
			launchbroker.SendEvent(fds[0], launchbroker.Event{Peer: &reply})
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}
	}()

	broker := egressproxy.New(func(context.Context, string, egressproxy.Endpoint) bool { return true })
	broker.SetPeerResolver(func(local, remote netip.AddrPort) (egressproxy.Peer, bool) {
		match, err := launchbroker.InspectPeer(clientBroker, local, remote, []uint64{88528})
		if err != nil || !match.Matched {
			return egressproxy.Peer{}, false
		}
		return egressproxy.Peer{Lineage: "lineage-d185", Owner: "git ls-remote", Leased: true}, true
	})
	broker.SetLoopbackConnectAuthority(func(string, uint16) bool { return true })
	addrs, err := broker.Start(egressproxy.Options{})
	if err != nil {
		t.Fatalf("broker.Start: %v", err)
	}
	defer func() { _ = broker.Close() }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK_D185"))
	}))
	defer upstream.Close()

	proxyURL, err := url.Parse("http://" + addrs.HTTP)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}}

	// 1. Positive: broker confirms peer attribution -> 200 OK.
	resp, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("positive proxy GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "OK_D185" {
		t.Fatalf("positive proxy GET unexpected: status=%d body=%q", resp.StatusCode, body)
	}

	// 2. Negative control: broker returns Matched=false -> 403 egress_unattributable.
	resp2, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("negative proxy GET: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden || !strings.Contains(string(body2), "egress_unattributable") {
		t.Fatalf("unrelated peer must receive 403 egress_unattributable: status=%d body=%q", resp2.StatusCode, body2)
	}

	// 3. Negative control: closed broker fails closed -> 403 egress_unattributable.
	<-serverDone
	_ = serverBroker.Close()
	resp3, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("closed-broker proxy GET: %v", err)
	}
	body3, _ := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden || !strings.Contains(string(body3), "egress_unattributable") {
		t.Fatalf("closed broker must fail closed with 403 egress_unattributable: status=%d body=%q", resp3.StatusCode, body3)
	}
}
