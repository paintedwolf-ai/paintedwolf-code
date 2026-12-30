package mcp_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"syscall"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/testutil"
)

type scriptedConnector struct {
	connects atomic.Int32
	calls    atomic.Int32
	onCall   func(attempt int, onStatus func(int)) (*sdkmcp.CallToolResult, error)
}

func (c *scriptedConnector) Connect(_ context.Context, _ mcp.MCPProviderEntry, opts mcp.ConnectOpts) (mcp.ProviderSession, error) {
	c.connects.Add(1)
	return &scriptedSession{conn: c, onStatus: opts.OnHTTPStatus}, nil
}

type scriptedSession struct {
	conn     *scriptedConnector
	onStatus func(int)
}

func (s *scriptedSession) ListTools(context.Context) ([]*sdkmcp.Tool, error) {
	return []*sdkmcp.Tool{{Name: "ping", Description: "Ping."}}, nil
}

func (s *scriptedSession) CallTool(_ context.Context, _ string, _ map[string]any) (*sdkmcp.CallToolResult, error) {
	n := int(s.conn.calls.Add(1))
	return s.conn.onCall(n, s.onStatus)
}

func (s *scriptedSession) Close() error { return nil }

func TestMCPCallToolReconnectsOnceWhenNothingRan(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failFirst func(onStatus func(int)) error
	}{
		{
			name: "http-404-session-unknown",
			failFirst: func(onStatus func(int)) error {
				if onStatus != nil {
					onStatus(http.StatusNotFound)
				}
				return errors.New("session not found")
			},
		},
		{
			name: "connection-closed-before-write",
			failFirst: func(func(int)) error {
				return sdkmcp.ErrConnectionClosed
			},
		},
		{
			name: "net-closed-before-write",
			failFirst: func(func(int)) error {
				return net.ErrClosed
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &scriptedConnector{
				onCall: func(attempt int, onStatus func(int)) (*sdkmcp.CallToolResult, error) {
					if attempt == 1 {
						return nil, tc.failFirst(onStatus)
					}
					return &sdkmcp.CallToolResult{
						Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok-after-reconnect"}},
					}, nil
				},
			}
			reg := newTestRegistry(t, conn, "svca")
			testutil.FailErr(t, "enable", reg.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "svca", true, ""))
			// SetProviderEnabled connected once for tool sync (device scope), so reset counters after enable.
			conn.connects.Store(0)
			conn.calls.Store(0)

			// First CallTool uses the pooled session (already connected during sync), gets failFirst,
			// evicts, reconnects once (+1 connect), and retries once (+1 call).
			out, err := reg.Calls.CallTool(t.Context(), mcp.CallScope{}, "svca", "ping", nil)
			testutil.FailErr(t, "CallTool should succeed after single reconnect", err)
			if out != "ok-after-reconnect" {
				t.Fatalf("out = %q, want ok-after-reconnect", out)
			}
			if got := conn.connects.Load(); got != 1 {
				t.Fatalf("reconnect count = %d, want 1", got)
			}
			if got := conn.calls.Load(); got != 2 {
				t.Fatalf("call count = %d, want 2", got)
			}
		})
	}
}

func TestMCPCallToolRetriesAtMostOnce(t *testing.T) {
	conn := &scriptedConnector{
		onCall: func(_ int, _ func(int)) (*sdkmcp.CallToolResult, error) {
			return nil, sdkmcp.ErrConnectionClosed
		},
	}
	reg := newTestRegistry(t, conn, "svca")
	testutil.FailErr(t, "enable", reg.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "svca", true, ""))
	conn.connects.Store(0)
	conn.calls.Store(0)

	if _, err := reg.Calls.CallTool(t.Context(), mcp.CallScope{}, "svca", "ping", nil); !errors.Is(err, sdkmcp.ErrConnectionClosed) {
		t.Fatalf("err = %v, want ErrConnectionClosed", err)
	}
	if got := conn.connects.Load(); got != 1 {
		t.Fatalf("reconnect count = %d, want 1", got)
	}
	if got := conn.calls.Load(); got != 2 {
		t.Fatalf("call count = %d, want 2 (initial + 1 retry)", got)
	}
}

func TestMCPCallToolDoesNotRetryUncertainMidFlightErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "eof", err: io.EOF},
		{name: "unexpected-eof", err: io.ErrUnexpectedEOF},
		{name: "econnreset", err: syscall.ECONNRESET},
		{name: "epipe", err: syscall.EPIPE},
		{name: "generic-error", err: errors.New("upstream failed mid-flight")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &scriptedConnector{
				onCall: func(_ int, _ func(int)) (*sdkmcp.CallToolResult, error) {
					return nil, tc.err
				},
			}
			reg := newTestRegistry(t, conn, "svca")
			testutil.FailErr(t, "enable", reg.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "svca", true, ""))
			conn.connects.Store(0)
			conn.calls.Store(0)

			_, err := reg.Calls.CallTool(t.Context(), mcp.CallScope{}, "svca", "ping", nil)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if got := conn.connects.Load(); got != 0 {
				t.Fatalf("reconnect count = %d, want 0 (must not retry uncertain error)", got)
			}
			if got := conn.calls.Load(); got != 1 {
				t.Fatalf("call count = %d, want 1", got)
			}
		})
	}
}
