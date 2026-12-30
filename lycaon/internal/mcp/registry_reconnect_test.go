package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

func TestMCPCallToolDoesNotRetryUncertainMidFlightErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "closed", err: net.ErrClosed},
		{name: "closed-pipe", err: io.ErrClosedPipe},
		{name: "session-ended", err: sdkmcp.ErrSessionMissing},
		{name: "closed-in-flight", err: sdkmcp.ErrConnectionClosed},
		{name: "eof", err: io.EOF},
		{name: "unexpected-eof", err: io.ErrUnexpectedEOF},
		{name: "econnreset", err: syscall.ECONNRESET},
		{name: "epipe", err: syscall.EPIPE},
		{name: "generic-error", err: errors.New("upstream failed mid-flight")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &scriptedConnector{
				onCall: func(_ int, status func(int)) (*sdkmcp.CallToolResult, error) {
					status(http.StatusNotFound)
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

type loopbackConnector struct {
	server *httptest.Server
	active *atomic.Pointer[mcp.ProviderSession]
}

func (c loopbackConnector) Connect(ctx context.Context, entry mcp.MCPProviderEntry, opts mcp.ConnectOpts) (mcp.ProviderSession, error) {
	client := mcp.SDKConnector{HTTPClient: c.server.Client()}
	session, err := client.Connect(ctx, mcp.MCPProviderEntry{ID: entry.ID, URL: c.server.URL}, opts)
	if err == nil {
		c.active.Store(&session)
	}
	return session, err
}

func TestToolSessionRecoveryCountsRemoteEffects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		missing  int32
		drop     bool
		overlap  bool
		requests int32
		effects  int32
	}{
		{"expired", 1, false, false, 2, 1},
		{"expired-again", 2, false, false, 2, 0},
		{"lost-reply", 0, true, false, 1, 1},
		{"other-request-expired", 0, true, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var active atomic.Pointer[mcp.ProviderSession]
			var calls, effects, sessions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				var request struct {
					ID     json.RawMessage
					Method string
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var result string
				switch request.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", fmt.Sprint(sessions.Add(1)))
					result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"fixture","version":"1"}}`
				case "tools/list":
					if tc.overlap && effects.Load() != 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					result = `{"tools":[{"name":"ping","inputSchema":{"type":"object"}}]}`
				case "tools/call":
					if calls.Add(1) <= tc.missing {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					effects.Add(1)
					if tc.overlap {
						ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
						defer cancel()
						if _, err := (*active.Load()).ListTools(ctx); !errors.Is(err, sdkmcp.ErrSessionMissing) {
							t.Errorf("concurrent list rejection: %v", err)
						}
					}
					if tc.drop {
						panic(http.ErrAbortHandler)
					}
					result = `{"content":[{"type":"text","text":"done"}]}`
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
					return
				default:
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
			}))
			t.Cleanup(server.Close)
			reg := newTestRegistry(t, loopbackConnector{server, &active})
			scope := mcp.CallScope{}
			testutil.FailErr(t, "enable", reg.Administration.SetProviderEnabled(t.Context(), scope, "svca", true, ""))
			out, err := reg.Calls.CallTool(t.Context(), scope, "svca", "ping", nil)
			if tc.drop {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Data["mcp_outcome_unknown"] != true {
					t.Fatalf("lost response must preserve uncertainty: %v", err)
				}
			} else if tc.effects == 1 {
				testutil.FailErr(t, "reconnect", err)
				if out != "done" {
					t.Fatalf("result = %q", out)
				}
			} else if !errors.Is(err, sdkmcp.ErrSessionMissing) {
				t.Fatalf("second rejection = %v", err)
			}
			if calls.Load() != tc.requests || effects.Load() != tc.effects {
				t.Fatalf("requests %d, remote effects %d", calls.Load(), effects.Load())
			}
		})
	}
}
