package mcp_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const removedProvider = "removed"

// removingConnector runs remove once, at the point named by when.
type removingConnector struct {
	mu     sync.Mutex
	when   string
	remove func()
	open   map[*removableSession]struct{}
}

type removableSession struct {
	conn     *removingConnector
	provider string
}

func (c *removingConnector) reached(point string) {
	c.mu.Lock()
	remove := c.remove
	if point != c.when {
		remove = nil
	} else {
		c.remove = nil
	}
	c.mu.Unlock()
	if remove != nil {
		remove()
	}
}

func (c *removingConnector) Connect(_ context.Context, entry mcp.MCPProviderEntry, _ mcp.ConnectOpts) (mcp.ProviderSession, error) {
	c.reached("connecting " + entry.ID)
	sess := &removableSession{conn: c, provider: entry.ID}
	c.mu.Lock()
	c.open[sess] = struct{}{}
	c.mu.Unlock()
	return sess, nil
}

func (c *removingConnector) openSessions(provider string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for sess := range c.open {
		if sess.provider == provider {
			n++
		}
	}
	return n
}

func (s *removableSession) ListTools(context.Context) ([]*sdkmcp.Tool, error) {
	s.conn.reached("listing " + s.provider)
	return []*sdkmcp.Tool{{Name: "query"}}, nil
}

func (s *removableSession) CallTool(context.Context, string, map[string]any) (*sdkmcp.CallToolResult, error) {
	return &sdkmcp.CallToolResult{}, nil
}

func (s *removableSession) Close() error {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	delete(s.conn.open, s)
	return nil
}

// A provider that is removed or turned off keeps no connection, whatever was
// reaching it at that moment.
func TestRemovedProviderKeepsNoConnection(t *testing.T) {
	removals := map[string]func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) error{
		"removed": func(ctx context.Context, reg *mcp.Runtime, _ mcp.CallScope) error {
			return reg.Administration.DeleteOverlay(ctx, removedProvider, "")
		},
		"turned off": func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) error {
			return reg.Administration.SetProviderEnabled(ctx, scope, removedProvider, false, "")
		},
		"turned off for the project": func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) error {
			return reg.Administration.SetProviderEnabled(ctx, scope, removedProvider, false, scope.ProjectDir)
		},
		"updated to off for the project": func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) error {
			off := false
			_, err := reg.Administration.UpdateProvider(ctx, scope, removedProvider, api.UpdateMcpProviderRequest{Enabled: &off}, scope.ProjectDir)
			return err
		},
	}
	uses := map[string]func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) bool{
		"check": func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) bool {
			for _, row := range reg.Administration.Check(ctx, scope) {
				if row.ProviderID == removedProvider && row.Status != api.McpCheckRowStatusDisabled {
					return true
				}
			}
			return false
		},
		"inspection": func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) bool {
			_, err := reg.Calls.ListTools(ctx, scope, removedProvider)
			return err == nil
		},
		"call": func(ctx context.Context, reg *mcp.Runtime, scope mcp.CallScope) bool {
			_, err := reg.Calls.CallTool(ctx, scope, removedProvider, "query", nil)
			return err == nil
		},
	}
	moments := []struct {
		name, when, distro string
		uses               []string
	}{
		{"while another is checked", "listing earlier", "providers:\n  - id: earlier\n    url: http://127.0.0.1:8764/mcp\n    enabled: true\n", []string{"check"}},
		{"while it connects", "connecting " + removedProvider, "providers: []\n", []string{"check", "inspection", "call"}},
	}
	for removal, remove := range removals {
		for _, moment := range moments {
			for _, use := range moment.uses {
				t.Run(removal+"/"+moment.name+"/"+use, func(t *testing.T) {
					stageDistro(t, moment.distro)
					conn := &removingConnector{open: map[*removableSession]struct{}{}}
					dir := t.TempDir()
					reg, err := mcp.NewRuntime(mcp.RuntimeOptions{
						StatePath: dir, GlobalOverridePath: filepath.Join(dir, "mcp.yaml"), Connector: conn,
					})
					testutil.FailErr(t, "NewRuntime", err)
					t.Cleanup(func() { _ = reg.Close(context.WithoutCancel(t.Context())) })
					reg.Tools.SetToolRegistry(tools.NewDefaultRegistry())
					reg.Catalog.SetProjectOverlayGate(func(context.Context, string) bool { return true })
					testutil.FailErr(t, "load", reg.Catalog.Load(t.Context()))
					project := t.TempDir()
					scope := mcp.ProjectScope("project", project, []string{project})
					_, err = reg.Administration.CreateProvider(t.Context(), scope, api.CreateMcpProviderRequest{
						Source: "custom", ID: removedProvider, URL: "http://127.0.0.1:8765/mcp",
					}, "")
					testutil.FailErr(t, "add provider", err)
					testutil.FailErr(t, "turn provider on", reg.Administration.SetProviderEnabled(t.Context(), scope, removedProvider, true, ""))
					discovery := conn.openSessions(removedProvider)

					var removeErr error
					removedNow := false
					conn.mu.Lock()
					conn.when = moment.when
					conn.remove = func() { removedNow, removeErr = true, remove(t.Context(), reg, scope) }
					conn.mu.Unlock()

					answered := uses[use](t.Context(), reg, scope)

					testutil.FailErr(t, "remove provider", removeErr)
					if !removedNow {
						t.Fatal("the provider was never removed")
					}
					if answered {
						t.Error("the removed provider still answered")
					}
					want := 0
					if removal == "turned off for the project" || removal == "updated to off for the project" {
						want = discovery
					}
					if got := conn.openSessions(removedProvider); got != want {
						t.Errorf("open connections = %d, want %d", got, want)
					}
				})
			}
		}
	}
}
