package browser

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/egress"
)

// loopbackProxy is a per-page local HTTP/CONNECT proxy attached to an enforced
// browser context via ProxyServer + ProxyBypassList="<-loopback>". It enforces
// LoopbackPolicy across Chromium's entire network stack (including WebSockets,
// Workers, ServiceWorkers, and OOPIFs) and refuses all non-local destinations
// so it can never act as an egress bypass for confined Chromium.
type loopbackProxy struct {
	ln        net.Listener
	selfPort  uint16
	server    *http.Server
	transport *http.Transport
	mu        sync.RWMutex
	policy    LoopbackPolicy
	closed    bool
	conns     map[net.Conn]struct{}
}

func startLoopbackProxy(ctx context.Context, policy LoopbackPolicy) (*loopbackProxy, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var selfPort uint16
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 && tcpAddr.Port <= 65535 {
		selfPort = uint16(tcpAddr.Port)
	}
	p := &loopbackProxy{
		ln:       ln,
		selfPort: selfPort,
		policy:   policy,
		conns:    make(map[net.Conn]struct{}),
		transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          16,
			IdleConnTimeout:       30 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return p, nil
}

func (p *loopbackProxy) Addr() string {
	if p == nil || p.ln == nil {
		return ""
	}
	return "http://" + p.ln.Addr().String()
}

func (p *loopbackProxy) SetPolicy(policy LoopbackPolicy) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.policy = policy
	p.mu.Unlock()
}

func (p *loopbackProxy) currentPolicy() LoopbackPolicy {
	p.mu.RLock()
	pol := p.policy
	p.mu.RUnlock()
	return pol
}

func (p *loopbackProxy) trackConn(c net.Conn) bool {
	if p == nil || c == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *loopbackProxy) untrackConn(c net.Conn) {
	if p == nil || c == nil {
		return
	}
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *loopbackProxy) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.closed = true
	active := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		active = append(active, c)
	}
	clear(p.conns)
	p.mu.Unlock()
	for _, c := range active {
		_ = c.Close()
	}
	if p.transport != nil {
		p.transport.CloseIdleConnections()
	}
	if p.server != nil {
		return p.server.Close()
	}
	if p.ln != nil {
		return p.ln.Close()
	}
	return nil
}

func (p *loopbackProxy) allowedDialTarget(host string, port uint16) (string, bool) {
	if !egress.LocalTargetHost(host) || port == 0 || (p.selfPort != 0 && port == p.selfPort) {
		return "", false
	}
	if !p.currentPolicy().AllowsHostPort(host, port) {
		return "", false
	}
	return net.JoinHostPort(dialLocalHost(host), strconv.Itoa(int(port))), true
}

func dialLocalHost(host string) string {
	trimmed := strings.TrimSpace(host)
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		unmapped := addr.Unmap()
		if unmapped.IsUnspecified() {
			if unmapped.Is6() {
				return "::1"
			}
			return "127.0.0.1"
		}
		return unmapped.String()
	}
	return "127.0.0.1"
}

func (p *loopbackProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *loopbackProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, ok := parseHostPortWithDefault(r.Host, "https")
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target, allowed := p.allowedDialTarget(host, port)
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	upstream, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if !p.trackConn(client) || !p.trackConn(upstream) {
		p.untrackConn(client)
		p.untrackConn(upstream)
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	defer func() {
		p.untrackConn(client)
		p.untrackConn(upstream)
		_ = client.Close()
		_ = upstream.Close()
	}()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if buf != nil && buf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(upstream, buf, int64(buf.Reader.Buffered()))
		}
		_, _ = io.Copy(upstream, client)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, upstream)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

func (p *loopbackProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	scheme := r.URL.Scheme
	if scheme == "" {
		scheme = "http"
	}
	hostport := r.URL.Host
	if hostport == "" {
		hostport = r.Host
	}
	host, port, ok := parseHostPortWithDefault(hostport, scheme)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target, allowed := p.allowedDialTarget(host, port)
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.URL.Scheme = "http"
	outReq.URL.Host = target
	outReq.Host = hostport
	stripHopHeaders(outReq.Header)
	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func stripHopHeaders(h http.Header) {
	for _, key := range []string{
		"Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization",
		"Keep-Alive", "TE", "Trailers", "Transfer-Encoding",
	} {
		h.Del(key)
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
