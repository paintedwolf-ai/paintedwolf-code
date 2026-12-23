package shell

import (
	"github.com/lycaon/lycaon/internal/testutil"
	"testing"
)

func TestReaderPeerFailureIsolation(t *testing.T) {
	const peer = "/db/peer.db"
	for _, boundary := range []string{"metadata", "capacity", "invalid binding", "alias"} {
		t.Run(boundary, func(t *testing.T) {
			h := graphHost(t)
			if boundary == "metadata" {
				s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, peer, false)
				testutil.FailErr(t, "create peer", err)
				_, err = s.store.c.ExecContext(t.Context(), "ALTER TABLE main.howl_objects ADD COLUMN extra TEXT")
				testutil.FailErr(t, "alter peer", err)
				testutil.FailErr(t, "close peer", s.close(t.Context()))
			}
			r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
			testutil.FailErr(t, "open", err)
			defer r.Close()
			sql := "ATTACH DATABASE ? AS peer"
			args := Parameters{Positional: []any{peer}}
			switch boundary {
			case "capacity":
				for _, alias := range []string{"p1", "p2", "p3", "p4"} {
					h.roots[alias] = alias
					c, err := r.Execute("ATTACH DATABASE ? AS "+alias, Parameters{Positional: []any{alias}})
					testutil.FailErr(t, "prepare peer", err)
					testutil.FailErr(t, "finish peer", c.Close())
				}
			case "invalid binding":
				args.Named = map[string]any{"extra": peer}
			case "alias":
				sql = "ATTACH ? AS main"
			}
			leases := h.holds
			if _, err := r.Execute(sql, args); err == nil {
				t.Fatal("invalid peer attached")
			}
			if h.holds != leases {
				t.Fatalf("retained leases %d want %d", h.holds, leases)
			}
			if _, err := r.Execute("select caller from peer.calls", Parameters{}); err == nil {
				t.Fatal("failed peer remained visible")
			}
			c, err := r.Execute("select caller from calls", Parameters{})
			testutil.FailErr(t, "unrelated read", err)
			row, err := c.Next()
			testutil.FailErr(t, "fetch", err)
			if len(row) != 1 || row[0] != "x" {
				t.Fatal(row)
			}
			testutil.FailErr(t, "close cursor", c.Close())
		})
	}
}
