package outboundhttp

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HopObservation is what the client saw on one hop: the request line and
// header fields as written, the peer it reached, and phase completion times
// measured from the start of the exchange. Command frontends present it; it
// never enters structured results.
type HopObservation struct {
	Method        string
	RequestTarget string
	// Sent holds the header fields in the order the transport wrote them.
	Sent []Header
	// SentBody counts the body bytes this hop sent.
	SentBody int64
	// Remote is the connected peer; it is invalid for a unix socket.
	Remote netip.AddrPort
	TLS    *TLSInfo
	// Phase times are cumulative from the exchange start, as curl reports
	// them. AppConnect is zero for a cleartext hop.
	NameLookup, Connect, AppConnect, StartTransfer time.Duration
}

type hopTracer struct {
	mu                sync.Mutex
	tcpStart, tcpDone time.Time
	tlsStart, tlsDone time.Time
	reqSent           time.Time
	ttfbTime          time.Time
	remote            netip.AddrPort
	sent              []Header
}

func newHopTracer(onConn func(local, remote netip.AddrPort), onGotConn func()) (*hopTracer, *httptrace.ClientTrace) {
	t := &hopTracer{}
	first := func(at *time.Time) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if at.IsZero() {
			*at = time.Now()
		}
	}
	trace := &httptrace.ClientTrace{
		ConnectStart:      func(string, string) { first(&t.tcpStart) },
		ConnectDone:       func(string, string, error) { first(&t.tcpDone) },
		TLSHandshakeStart: func() { first(&t.tlsStart) },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { first(&t.tlsDone) },
		WroteRequest:      func(httptrace.WroteRequestInfo) { first(&t.reqSent) },
		GotFirstResponseByte: func() {
			first(&t.ttfbTime)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if onGotConn != nil {
				onGotConn()
			}
			if local, ok := info.Conn.LocalAddr().(*net.TCPAddr); ok && onConn != nil {
				if remote, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
					onConn(local.AddrPort(), remote.AddrPort())
				}
			}
			if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				t.mu.Lock()
				t.remote = addr.AddrPort()
				t.mu.Unlock()
			}
		},
		WroteHeaderField: func(key string, values []string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if key == ":authority" {
				key = "Host"
			} else if strings.HasPrefix(key, ":") {
				return
			}
			for _, value := range values {
				t.sent = append(t.sent, Header{Name: key, Value: value})
			}
		},
	}
	return t, trace
}

// observeBody counts what the transport takes of the request body and tells
// dispatch when it takes the first of it. The transport may report a finished
// write only after the answer has arrived, so the bytes are counted as they
// leave.
func observeBody(req *http.Request, dispatch *dispatchObserver) *atomic.Int64 {
	sent := &atomic.Int64{}
	if req.Body == nil || req.Body == http.NoBody {
		return sent
	}
	req.Body = &countedBody{req.Body, sent}
	if again := req.GetBody; again != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			body, err := again()
			if err != nil {
				return nil, err
			}
			return &countedBody{body, sent}, nil
		}
	}
	if dispatch != nil {
		req.Body = &dispatchBody{ReadCloser: req.Body, obs: dispatch}
	}
	return sent
}

type countedBody struct {
	io.ReadCloser
	sent *atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.sent.Add(int64(n))
	return n, err
}

func (t *hopTracer) timing(ioStarted time.Time, dnsElapsed int64) *HopTiming {
	t.mu.Lock()
	defer t.mu.Unlock()
	var tcpConnect, tlsDuration, ttfb int64
	if !t.tcpDone.IsZero() && !t.tcpStart.IsZero() {
		tcpConnect = t.tcpDone.Sub(t.tcpStart).Milliseconds()
	}
	if !t.tlsDone.IsZero() && !t.tlsStart.IsZero() {
		tlsDuration = t.tlsDone.Sub(t.tlsStart).Milliseconds()
	}
	if !t.ttfbTime.IsZero() {
		if !t.reqSent.IsZero() {
			ttfb = t.ttfbTime.Sub(t.reqSent).Milliseconds()
		} else {
			ttfb = t.ttfbTime.Sub(ioStarted).Milliseconds() - dnsElapsed - tcpConnect - tlsDuration
			if ttfb < 0 {
				ttfb = 0
			}
		}
	}
	return &HopTiming{
		DNS:        dnsElapsed,
		TCPConnect: tcpConnect,
		TLS:        tlsDuration,
		TTFB:       ttfb,
	}
}

// observation records the hop against the exchange start. A phase the hop
// never reached reports the preceding phase's time, so the values stay
// ordered as curl's are.
func (t *hopTracer) observation(begun, resolved time.Time, method, target string) *HopObservation {
	t.mu.Lock()
	defer t.mu.Unlock()
	since := func(at time.Time, floor time.Duration) time.Duration {
		if at.IsZero() || at.Sub(begun) < floor {
			return floor
		}
		return at.Sub(begun)
	}
	o := &HopObservation{Method: method, RequestTarget: target, Sent: append([]Header(nil), t.sent...), Remote: t.remote}
	o.NameLookup = since(resolved, 0)
	o.Connect = since(t.tcpDone, o.NameLookup)
	if !t.tlsDone.IsZero() {
		o.AppConnect = since(t.tlsDone, o.Connect)
	}
	o.StartTransfer = since(t.ttfbTime, max(o.Connect, o.AppConnect))
	return o
}

// dispatchObserver reports when request material leaves host custody on the
// first hop. Headers leave on the first connection write after the transport
// hands over a ready connection, so dial, proxy and TLS handshake bytes never
// count. Body bytes leave on the first connection write after the transport
// reads the body: it buffers what it reads, so a read alone has sent nothing.
// Neither event claims the recipient received anything.
type dispatchObserver struct {
	mu          sync.Mutex
	conns       []net.Conn
	connReady   bool
	finished    bool
	inFlight    int
	drained     chan struct{}
	onHeaders   func()
	onBody      func()
	headersOnce sync.Once
	bodyOnce    sync.Once
	bodyPending bool
}

func observeDispatch(transport *http.Transport, onHeaders, onBody func()) *dispatchObserver {
	obs := &dispatchObserver{onHeaders: onHeaders, onBody: onBody}
	dial := transport.DialContext
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		obs.mu.Lock()
		if obs.finished {
			obs.mu.Unlock()
			_ = conn.Close()
			return nil, net.ErrClosed
		}
		obs.conns = append(obs.conns, conn)
		obs.mu.Unlock()
		return &dispatchConn{Conn: conn, obs: obs}, nil
	}
	return obs
}

func (o *dispatchObserver) gotConn() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.connReady = true
	o.mu.Unlock()
}

func (o *dispatchObserver) wrote() {
	o.mu.Lock()
	headers := o.connReady
	body := o.connReady && o.bodyPending
	o.mu.Unlock()
	if headers && o.onHeaders != nil {
		o.headersOnce.Do(o.onHeaders)
	}
	if body && o.onBody != nil {
		o.bodyOnce.Do(o.onBody)
	}
}

func (o *dispatchObserver) beginWrite() bool {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return false
	}
	o.inFlight++
	o.mu.Unlock()
	return true
}

func (o *dispatchObserver) endWrite() {
	o.mu.Lock()
	o.inFlight--
	var drained chan struct{}
	if o.finished && o.inFlight == 0 {
		drained = o.drained
		o.drained = nil
	}
	o.mu.Unlock()
	if drained != nil {
		close(drained)
	}
}

// finish marks the hop finished, closes hop connections, and waits for any
// in-flight write callback to finish before the hop returns or advances to a
// redirect.
func (o *dispatchObserver) finish() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.finished = true
	conns := append([]net.Conn(nil), o.conns...)
	var drained chan struct{}
	if o.inFlight > 0 {
		if o.drained == nil {
			o.drained = make(chan struct{})
		}
		drained = o.drained
	}
	o.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	if drained != nil {
		<-drained
	}
}

func (o *dispatchObserver) bodyRead() {
	o.mu.Lock()
	o.bodyPending = true
	o.mu.Unlock()
}

type dispatchConn struct {
	net.Conn
	obs *dispatchObserver
}

// Write records the hand-off before the bytes can leave. The response can
// settle the request while a write is still returning, and a value that may
// have reached the server must never be recorded as undispatched. Writes that
// begin after finish send nothing, report nothing, and return net.ErrClosed,
// so every byte that leaves was recorded first without exception.
func (c *dispatchConn) Write(p []byte) (int, error) {
	if !c.obs.beginWrite() {
		return 0, net.ErrClosed
	}
	defer c.obs.endWrite()
	if len(p) > 0 {
		c.obs.wrote()
	}
	return c.Conn.Write(p)
}

type dispatchBody struct {
	io.ReadCloser
	obs *dispatchObserver
}

func (b *dispatchBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.obs.bodyRead()
	}
	return n, err
}
