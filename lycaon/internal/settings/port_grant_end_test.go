package settings

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every way a local-port grant can end reaches its watchers, and a watcher
// already reads the gate without it.
func TestEveryEndOfALocalPortGrantIsAnnounced(t *testing.T) {
	listen := hitl.LocalPort{AnyPort: true, Listen: true}
	chat := func(expires *time.Time) hitl.ApprovalGrant {
		return hitl.ApprovalGrant{
			ID: "chat-port", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ExpiresAt: expires,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, LocalPort: &listen},
		}
	}
	device := func(expires *time.Time) ApprovalGrant {
		return ApprovalGrant{
			ID: "device-port", Scope: hitl.ApprovalGrantScopeDevice, Category: ApprovalCategoryLocalPort, LocalPort: &listen,
			Pattern: "listen", Title: "Allow local listening", Coverage: "any port", ExpiresAt: expires,
			GrantedByPersonID: testutil.HostOwner().ID, GrantedAt: time.Now().UTC(), ExpiresWhen: "revoked", ReaskWhen: "revoked",
		}
	}
	for name, tc := range map[string]struct {
		chat, durable bool
		expires       bool
		end           func(*RuleApprovalGate) error
	}{
		"chat revoked": {chat: true, end: func(g *RuleApprovalGate) error {
			_, err := g.RevokeGrant("chat-port")
			return err
		}},
		"chat forgotten": {chat: true, end: func(g *RuleApprovalGate) error {
			g.grants.forget("chat")
			return nil
		}},
		"chat store closed": {chat: true, end: func(g *RuleApprovalGate) error {
			g.grants.close()
			return nil
		}},
		"chat expired": {chat: true, expires: true},
		"device revoked": {durable: true, end: func(g *RuleApprovalGate) error {
			_, err := g.RevokeGrant("device-port")
			return err
		}},
		"device settings replaced": {durable: true, end: func(g *RuleApprovalGate) error {
			return g.store.PutGlobal(ApprovalConfig{})
		}},
		"device expired": {durable: true, expires: true},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "approval store", err)
			t.Cleanup(store.Close)
			gate := &RuleApprovalGate{store: store, grants: newSessionGrants()}
			t.Cleanup(gate.grants.close)

			remaining := make(chan int, 8)
			var expires *time.Time
			if tc.expires {
				at := time.Now().Add(time.Second)
				expires = &at
			}
			if tc.chat && !gate.grants.put(chat(expires)) {
				t.Fatal("chat grant was not installed")
			}
			if tc.durable {
				_, err = store.UpsertGlobalGrant(device(expires))
				testutil.FailErr(t, "install device grant", err)
			}
			if got := len(gate.PortGrants("chat", "project")); got != 1 {
				t.Fatalf("grants before the end = %d", got)
			}
			stop := gate.WatchPortGrants(func() { remaining <- len(gate.PortGrants("chat", "project")) })
			defer stop()

			if tc.end != nil {
				testutil.FailErr(t, "end grant", tc.end(gate))
				if len(remaining) == 0 {
					t.Fatal("the grant ended without telling its watchers")
				}
			}
			if got := testutil.Receive(t, "announced end", remaining); got != 0 {
				t.Fatalf("watcher still read %d grants", got)
			}
		})
	}
}
