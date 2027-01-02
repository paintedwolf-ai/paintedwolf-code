package toolexecution

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

type memorySocketRuntime struct {
	task      []confine.SocketGrant
	bySession map[string][]confine.SocketGrant
	permits   map[string]confine.SocketGrant
	used      map[string]bool
}

func (r *memorySocketRuntime) sessionGrants(chatSessionID string) []confine.SocketGrant {
	if r.bySession != nil {
		return r.bySession[chatSessionID]
	}
	return r.task
}

func (r *memorySocketRuntime) AppliedGrants(chatSessionID string) []confine.SocketGrant {
	return append([]confine.SocketGrant(nil), r.sessionGrants(chatSessionID)...)
}

func (*memorySocketRuntime) ReplacedSockets(string, []confine.SocketGrant) []string { return nil }

func (r *memorySocketRuntime) AuthorizedGrants(chatSessionID string, identity hitl.EffectPermitIdentity, actionDigest string, requested []confine.SocketGrant) []confine.SocketGrant {
	out := make([]confine.SocketGrant, 0, len(requested))
	for _, g := range requested {
		key := identity.SessionID + "|" + identity.ToolCallID + "|" + identity.ExecutionID + "|" + actionDigest + "|" + g.ApprovedPath + "|" + g.ResolvedPath + "|" + g.Binding.Key()
		if r.used[key] {
			continue
		}
		if _, ok := r.permits[key]; ok {
			out = append(out, g)
		}
		for _, tg := range r.sessionGrants(chatSessionID) {
			if tg.ApprovedPath == g.ApprovedPath && tg.ResolvedPath == g.ResolvedPath && tg.Binding.Key() == g.Binding.Key() {
				out = append(out, g)
			}
		}
	}
	return out
}

func (r *memorySocketRuntime) GrantChat(chatSessionID string, g confine.SocketGrant, _, _, _ string, _ *time.Time) bool {
	if r.bySession != nil {
		r.bySession[chatSessionID] = append(r.bySession[chatSessionID], g)
		return true
	}
	r.task = append(r.task, g)
	return true
}

func (r *memorySocketRuntime) IssuePermit(_ string, identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) {
	if r.permits == nil {
		r.permits = map[string]confine.SocketGrant{}
	}
	key := identity.SessionID + "|" + identity.ToolCallID + "|" + identity.ExecutionID + "|" + actionDigest + "|" + g.ApprovedPath + "|" + g.ResolvedPath + "|" + g.Binding.Key()
	r.permits[key] = g
}

func (r *memorySocketRuntime) ConsumePermit(identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) (bool, error) {
	key := identity.SessionID + "|" + identity.ToolCallID + "|" + identity.ExecutionID + "|" + actionDigest + "|" + g.ApprovedPath + "|" + g.ResolvedPath + "|" + g.Binding.Key()
	if r.used == nil {
		r.used = map[string]bool{}
	}
	if r.used[key] {
		return false, nil
	}
	if _, ok := r.permits[key]; !ok {
		return false, nil
	}
	r.used[key] = true
	return true, nil
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lyc-sk-") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "mkdir temp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func listenUnixSocket(t *testing.T, path string) net.Listener {
	t.Helper()
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(path)
	})
	return ln
}

func socketInvocationContext(t *testing.T) context.Context {
	t.Helper()
	state, err := os.MkdirTemp("/tmp", "ss-") //nolint:usetesting // Kernel socket addresses are bounded.
	testutil.FailErr(t, "socket reference state", err)
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(state, "state"))
	ctx, scope := socketref.WithScope(t.Context())
	t.Cleanup(scope.Close)
	return ctx
}

func retainedTestSocket(t *testing.T, grant confine.SocketGrant) confine.SocketGrant {
	t.Helper()
	lease, err := socketref.Capture(grant.ApprovedPath)
	testutil.FailErr(t, "retain fixture socket", err)
	t.Cleanup(lease.Close)
	grant.Binding = lease.Binding()
	return grant
}
