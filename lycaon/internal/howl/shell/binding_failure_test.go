package shell

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A database whose authority is gone is the same stale binding whether the
// caller opened it, attached it or already held it.
func TestLostAuthorityIsStaleOnEveryRoute(t *testing.T) {
	const peer = "/db/peer.db"
	h := graphHost(t)
	open := func() *Reader {
		t.Helper()
		r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
		testutil.FailErr(t, "open", err)
		return r
	}
	r := open()
	defer r.Close()
	root := h.roots[peer]
	h.blocked[root] = true
	_, attach := r.Execute("ATTACH DATABASE ? AS peer", Parameters{Positional: []any{peer}})
	_, primary := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{peer}})
	delete(h.blocked, root)
	held := open()
	defer held.Close()
	h.blocked[h.roots[mainPath]] = true
	_, use := held.Execute("SELECT 1", Parameters{})
	for route, err := range map[string]error{"attach": attach, "primary": primary, "held": use} {
		if err == nil || Kind(err) != Stale {
			t.Errorf("%s: %q %v", route, Kind(err), err)
		}
	}
}
