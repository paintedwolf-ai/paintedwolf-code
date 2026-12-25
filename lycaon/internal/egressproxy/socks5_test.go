package egressproxy_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/hosttest"
)

func TestSocksNegotiatesNoAuthAndRefusesOtherMethods(t *testing.T) {
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool { return true }, leasedPeer("live"))
	addrs, err := p.Start()
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	// The caller sends no credential; the broker reads identity from the peer.
	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		testutil.FailErr(t, "conn.Write failed", err)
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		testutil.FailErr(t, "io.ReadFull failed", err)
	}
	if resp[1] != 0x00 {
		t.Fatalf("no-auth should be selected, got method %d", resp[1])
	}

	// A client offering only user/pass has nothing the broker accepts.
	conn2, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial2", err)
	defer func() { _ = conn2.Close() }()
	if _, err := conn2.Write([]byte{0x05, 0x01, 0x02}); err != nil {
		testutil.FailErr(t, "conn2.Write failed", err)
	}
	if _, err := io.ReadFull(conn2, resp[:]); err != nil {
		testutil.FailErr(t, "io.ReadFull failed", err)
	}
	if resp[1] != 0xff {
		t.Fatalf("user/pass-only should be refused, got method %d", resp[1])
	}
}

func TestSocksRefusesAfterTheLeaseEnds(t *testing.T) {
	var live atomic.Bool
	live.Store(true)
	decided := false
	dialed := false
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool {
		decided = true
		return true
	}, leasedPeer("live"))
	p.SetLeaseCheck(func(string) bool { return live.Load() })
	dialEndpoint := func(context.Context, egressproxy.Endpoint) (net.Conn, error) {
		dialed = true
		return nil, io.EOF
	}
	addrs, err := p.Start(egressproxy.Options{DialEndpoint: dialEndpoint})
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = conn.Close() }()
	if err := socksClientHandshake(conn); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	live.Store(false)
	if err := socksClientConnectDomain(conn, "stale.example", 443); err == nil {
		t.Fatal("an ended lease still connected")
	}
	if decided || dialed {
		t.Fatalf("revoked token reached policy/dial: decided=%t dialed=%t", decided, dialed)
	}
}

func TestSocksRechecksTheLeaseAfterAParkedDecision(t *testing.T) {
	var live atomic.Bool
	live.Store(true)
	decisionStarted := make(chan struct{})
	releaseDecision := make(chan struct{})
	dialed := false
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool {
		close(decisionStarted)
		<-releaseDecision
		return true
	}, leasedPeer("live"))
	p.SetLeaseCheck(func(string) bool { return live.Load() })
	dialEndpoint := func(context.Context, egressproxy.Endpoint) (net.Conn, error) {
		dialed = true
		return nil, io.EOF
	}
	addrs, err := p.Start(egressproxy.Options{DialEndpoint: dialEndpoint})
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = conn.Close() }()
	if err := socksClientHandshake(conn); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	result := make(chan error, 1)
	go func() { result <- socksClientConnectDomain(conn, "parked.example", 443) }()
	<-decisionStarted
	live.Store(false)
	close(releaseDecision)
	if err := <-result; err == nil {
		t.Fatal("revoked parked connection succeeded")
	}
	if dialed {
		t.Fatal("revoked parked connection dialed")
	}
}

func TestSocksRejectsNonzeroReservedByte(t *testing.T) {
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool {
		t.Fatal("destination policy reached for malformed request")
		return true
	}, leasedPeer("tok"))
	addrs, err := p.Start()
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = conn.Close() }()
	if err := socksClientHandshake(conn); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if _, err := conn.Write([]byte{0x05, 0x01, 0x01, 0x01, 1, 1, 1, 1, 0, 80}); err != nil {
		t.Fatalf("write request: %v", err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if reply[1] == 0x00 {
		t.Fatal("nonzero reserved byte succeeded")
	}
}

func TestSocksConnectDomainAfterAllow(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen upstream", err)
	defer func() { _ = upstream.Close() }()
	go func() {
		c, _ := upstream.Accept()
		if c != nil {
			_, _ = c.Write([]byte("ok"))
			_ = c.Close()
		}
	}()

	upPort := uint16(upstream.Addr().(*net.TCPAddr).Port)
	var resolved atomic.Bool
	p := brokerWith(func(_ context.Context, lineage string, ep egressproxy.Endpoint) bool {
		if lineage != "tok" || ep.Host.String() != "proxy-target.test" || ep.Port != upPort {
			return false
		}
		resolved.Store(true)
		return true
	}, leasedPeer("tok"))
	dialEndpoint := func(context.Context, egressproxy.Endpoint) (net.Conn, error) {
		if !resolved.Load() {
			t.Fatal("dial before allow decision")
		}
		return net.Dial("tcp", upstream.Addr().String())
	}
	addrs, err := p.Start(egressproxy.Options{DialEndpoint: dialEndpoint})
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial socks", err)
	defer func() { _ = conn.Close() }()
	if err := socksClientHandshake(conn); err != nil {
		testutil.FailErr(t, "socksClientHandshake failed", err)
	}
	port := upPort
	if err := socksClientConnectDomain(conn, "proxy-target.test", port); err != nil {
		testutil.FailErr(t, "socksClientConnectDomain failed", err)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ok" {
		t.Fatalf("relay=%q err=%v", buf, err)
	}
}

func TestSocksDenySkipsDial(t *testing.T) {
	dialed := false
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool { return false }, leasedPeer("tok"))
	dialEndpoint := func(context.Context, egressproxy.Endpoint) (net.Conn, error) {
		dialed = true
		return nil, io.EOF
	}
	addrs, err := p.Start(egressproxy.Options{DialEndpoint: dialEndpoint})
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = conn.Close() }()
	_ = socksClientHandshake(conn)
	_ = socksClientConnectDomain(conn, "deny.test", 443)
	if dialed {
		t.Fatal("denied CONNECT must not dial upstream")
	}
}

func TestSocksRejectsBindAndUDPAssociate(t *testing.T) {
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool {
		t.Fatal("policy must not run for unsupported commands")
		return true
	}, leasedPeer("tok"))
	dialEndpoint := func(context.Context, egressproxy.Endpoint) (net.Conn, error) {
		t.Fatal("dial must not run for unsupported commands")
		return nil, io.EOF
	}
	addrs, err := p.Start(egressproxy.Options{DialEndpoint: dialEndpoint})
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	for _, cmd := range []byte{0x02, 0x03} { // BIND, UDP ASSOCIATE
		conn, err := net.Dial("tcp", addrs.SOCKS)
		testutil.FailErr(t, "dial", err)
		if err := socksClientHandshake(conn); err != nil {
			_ = conn.Close()
			t.Fatalf("handshake: %v", err)
		}
		// CONNECT request shape with unsupported CMD.
		req := []byte{0x05, cmd, 0x00, 0x01, 127, 0, 0, 1, 0, 80}
		if _, err := conn.Write(req); err != nil {
			_ = conn.Close()
			testutil.FailErr(t, "conn.Write failed", err)
		}
		hdr := make([]byte, 10) // VER REP RSV ATYP + IPv4 + PORT
		if _, err := io.ReadFull(conn, hdr); err != nil {
			_ = conn.Close()
			t.Fatalf("cmd %d reply: %v", cmd, err)
		}
		_ = conn.Close()
		if hdr[1] != 0x07 { // command not supported
			t.Fatalf("cmd %d reply=%d want 0x07", cmd, hdr[1])
		}
	}
}

func TestStartRollbackOnSocksFailure(t *testing.T) {
	p := egressproxy.New(nil)
	var httpListener net.Listener
	calls := 0
	addrs, err := p.Start(egressproxy.Options{
		ListenHTTP: func(network, address string) (net.Listener, error) {
			listener, err := net.Listen(network, address)
			if err == nil {
				httpListener = listener
				t.Cleanup(func() { _ = listener.Close() })
			}
			return listener, err
		},
		ListenSOCKS: func(network, address string) (net.Listener, error) {
			calls++
			return nil, io.EOF
		},
	})
	if !errors.Is(err, io.EOF) || addrs != (egressproxy.Addrs{}) {
		t.Fatalf("failed start published endpoint or lost its error: addrs=%+v err=%v", addrs, err)
	}
	if calls != 1 || httpListener == nil {
		t.Fatalf("HTTP must start before the failed SOCKS listen: calls=%d listener=%v", calls, httpListener)
	}
	conn, err := net.DialTimeout("tcp", httpListener.Addr().String(), time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("HTTP listener accepted a connection after start rolled back")
	}
}

func TestCloseStopsAuthenticatedConnectionAwaitingRequest(t *testing.T) {
	p := brokerWith(nil, leasedPeer("live"))
	addrs, err := p.Start()
	testutil.FailErr(t, "Start", err)
	conn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = conn.Close() }()
	if err := socksClientHandshake(conn); err != nil {
		t.Fatalf("handshake: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- p.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-t.Context().Done():
		t.Fatal("Close waited on an authenticated idle connection")
	}
}

func TestDialAttributedTCPDispositionsAndSocksDialFailureReply(t *testing.T) {
	ep := egressproxy.Endpoint{Host: hosttest.Host("dial-target.test"), Port: 22, Transport: egressproxy.TransportSocksTCP}
	peer := egressproxy.Peer{Leased: true, Lineage: "tok"}
	var nilBroker *egressproxy.Broker
	if res, err := nilBroker.DialAttributedTCP(t.Context(), peer, ep); res.Conn != nil || res.Disposition != egressproxy.TCPDialFailed || err == nil {
		t.Fatalf("nil broker DialAttributedTCP = (%+v, %v), want nil Conn, TCPDialFailed, err", res, err)
	}

	var dialErr error
	p := brokerWith(func(context.Context, string, egressproxy.Endpoint) bool { return true }, leasedPeer("tok"))
	addrs, err := p.Start(egressproxy.Options{
		DialEndpoint: func(context.Context, egressproxy.Endpoint) (net.Conn, error) {
			return nil, dialErr
		},
	})
	testutil.FailErr(t, "Start", err)
	defer func() { _ = p.Close() }()

	dialErr = egressproxy.ErrLoopbackNotAuthorized
	if res, err := p.DialAttributedTCP(t.Context(), peer, ep); res.Conn != nil || res.Disposition != egressproxy.TCPDialEndpointDenied || !errors.Is(err, egressproxy.ErrLoopbackNotAuthorized) {
		t.Fatalf("loopback unauthorized DialAttributedTCP = (%+v, %v)", res, err)
	}

	dialErr = errors.New("upstream unreachable")
	if res, err := p.DialAttributedTCP(t.Context(), peer, ep); res.Conn != nil || res.Disposition != egressproxy.TCPDialFailed || err == nil {
		t.Fatalf("failed upstream DialAttributedTCP = (%+v, %v)", res, err)
	}

	socksConn, err := net.Dial("tcp", addrs.SOCKS)
	testutil.FailErr(t, "dial socks", err)
	defer func() { _ = socksConn.Close() }()
	testutil.FailErr(t, "socks handshake", socksClientHandshake(socksConn))

	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(ep.Host.String()))}
	req = append(req, ep.Host.String()...)
	req = append(req, 0x00, 22)
	_, err = socksConn.Write(req)
	testutil.FailErr(t, "write socks connect", err)
	hdr := make([]byte, 10)
	_, err = io.ReadFull(socksConn, hdr)
	testutil.FailErr(t, "read socks reply", err)
	if hdr[1] != 0x04 {
		t.Fatalf("socks dial failure reply = 0x%02x, want 0x04 (host unreachable)", hdr[1])
	}
}

func socksClientHandshake(conn net.Conn) error {
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return err
	}
	if resp[1] != 0x00 {
		return io.EOF
	}
	return nil
}

func socksClientConnectDomain(conn net.Conn, host string, port uint16) error {
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}
	req = append(req, host...)
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], port)
	req = append(req, p[:]...)
	if _, err := conn.Write(req); err != nil {
		return err
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return err
	}
	if hdr[1] != 0x00 {
		return io.EOF
	}
	// Consume BND.ADDR + BND.PORT from the server reply.
	switch hdr[3] {
	case 0x01:
		_, err := io.ReadFull(conn, make([]byte, 4+2))
		return err
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return err
		}
		_, err := io.ReadFull(conn, make([]byte, int(l[0])+2))
		return err
	case 0x04:
		_, err := io.ReadFull(conn, make([]byte, 16+2))
		return err
	default:
		return io.EOF
	}
}

func TestClassifyDialErrorAndDetailedEndpointReason(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{err: nil, want: ""},
		{err: context.Canceled, want: "canceled"},
		{err: context.DeadlineExceeded, want: "timeout"},
		{err: syscall.ETIMEDOUT, want: "timeout"},
		{err: &net.DNSError{Err: "no such host", Name: "missing.test"}, want: "dns_failed"},
		{err: &net.DNSError{Err: "i/o timeout", Name: "slow.test", IsTimeout: true}, want: "timeout"},
		{err: syscall.ECONNREFUSED, want: "connection_refused"},
		{err: syscall.ENETUNREACH, want: "network_unreachable"},
		{err: syscall.EHOSTUNREACH, want: "network_unreachable"},
		{err: syscall.ECONNRESET, want: "connection_reset"},
		{err: io.EOF, want: "dial_error"},
	}
	for _, tc := range cases {
		if got := egressproxy.ClassifyDialError(tc.err); got != tc.want {
			t.Fatalf("ClassifyDialError(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}

	var nilBroker *egressproxy.Broker
	ep, err := egressproxy.ParseTCPEndpoint("git.example", 22)
	testutil.FailErr(t, "ParseTCPEndpoint", err)
	res, err := nilBroker.DialAttributedTCP(t.Context(), egressproxy.Peer{Leased: true, Lineage: "tok"}, ep)
	if err == nil || res.Disposition != egressproxy.TCPDialFailed || res.Stage != "broker_setup" || res.ErrorClass != "broker_unavailable" {
		t.Fatalf("nil broker dial = %+v err=%v", res, err)
	}

	b := egressproxy.New(nil)
	b.SetEndpointReasonDecider(func(_ context.Context, _ string, got egressproxy.Endpoint) egressproxy.EndpointDecision {
		if got.Host.String() == "denied.example" {
			return egressproxy.EndpointDecision{Allowed: false, Reason: "egress_rule_deny"}
		}
		return egressproxy.EndpointDecision{Allowed: true}
	})
	deniedEP, err := egressproxy.ParseTCPEndpoint("denied.example", 22)
	testutil.FailErr(t, "ParseTCPEndpoint denied", err)
	res, err = b.DialAttributedTCP(t.Context(), egressproxy.Peer{Leased: true, Lineage: "tok"}, deniedEP)
	if err == nil || res.Disposition != egressproxy.TCPDialEndpointDenied || res.Stage != "policy" || res.PolicyReason != "egress_rule_deny" {
		t.Fatalf("denied endpoint dial = %+v err=%v", res, err)
	}

	res, err = b.DialAttributedTCP(t.Context(), egressproxy.Peer{Leased: false, Lineage: "tok"}, ep)
	if err == nil || res.Disposition != egressproxy.TCPDialLeaseEnded || res.Stage != "lease" {
		t.Fatalf("unleased peer dial = %+v err=%v", res, err)
	}
}
