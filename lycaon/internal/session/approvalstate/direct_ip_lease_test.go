package approvalstate

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
)

func testLease(action, request, confinement string) hitl.DirectIPLease {
	return hitl.DirectIPLease{
		ActionDigest:         action,
		RequestDigest:        request,
		ConfinementDigest:    confinement,
		DeclaredDestinations: []string{"udp://time.nist.gov:123"},
		CommandSummary:       "ntpdate time.nist.gov",
	}
}

func applyDirectIPChatGrant(store hitl.CapabilityGrantStore, chatSessionID string, lease hitl.DirectIPLease, grantID, checkpointID string, expiresAt *time.Time) bool {
	subj := &hitl.DirectIPSubject{Lease: lease}
	grant := hitl.ApprovalGrant{
		ID:               grantID,
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    chatSessionID,
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: subj.Pattern(), DirectIP: subj},
		ExpiresAt:        expiresAt,
		OwnerOperationID: checkpointID,
	}
	created, err := store.ApplyGrant(grant)
	return err == nil && created
}

// Each digest participates in the lease identity.
func TestDirectIPLeaseCoversOnlyTheExactAction(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := NewDirectIPCapabilityRuntime(store)
	lease := testLease("action-a", "req-a", "conf-a")
	applyDirectIPChatGrant(store, "root", lease, "grant_a", "cp-1", nil)

	if !rt.LeaseCovers("root", lease) {
		t.Fatal("the granted action is not covered by its own lease")
	}
	for name, other := range map[string]hitl.DirectIPLease{
		"different command":     testLease("action-b", "req-a", "conf-a"),
		"widened declaration":   testLease("action-a", "req-b", "conf-a"),
		"different confinement": testLease("action-a", "req-a", "conf-b"),
	} {
		if rt.LeaseCovers("root", other) {
			t.Fatalf("%s rode the lease — the identity triple is the whole predicate", name)
		}
	}
	if rt.LeaseCovers("other-root", lease) {
		t.Fatal("a lease crossed session trees")
	}
}

// Incomplete leases have no authority subject.
func TestDirectIPIncompleteLeaseNeverStoresOrMatches(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := NewDirectIPCapabilityRuntime(store)
	partial := hitl.DirectIPLease{ActionDigest: "action-a", RequestDigest: "req-a"}
	applyDirectIPChatGrant(store, "root", partial, "grant_a", "cp-1", nil)
	if rt.LeaseCovers("root", partial) {
		t.Fatal("an incomplete lease matched")
	}
	if len(store.ListGrants("root")) != 0 {
		t.Fatal("an incomplete lease was stored")
	}
	applyDirectIPChatGrant(store, "root", testLease("action-a", "req-a", "conf-a"), "grant_b", "cp-2", nil)
	if rt.LeaseCovers("root", partial) {
		t.Fatal("an incomplete probe matched a stored lease")
	}
}

func TestDirectIPLeaseExpiryStopsCoverButKeepsTheRow(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := NewDirectIPCapabilityRuntime(store)
	lease := testLease("action-a", "req-a", "conf-a")
	past := time.Now().UTC().Add(-time.Minute)
	applyDirectIPChatGrant(store, "root", lease, "grant_a", "cp-1", &past)

	if rt.LeaseCovers("root", lease) {
		t.Fatal("an expired lease still covered")
	}
	// Expired rows remain available for review.
	if len(store.ListGrants("root")) != 1 {
		t.Fatal("the expired lease left the Settings list")
	}
}

func TestDirectIPLeaseKeepsSeparateInstallers(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	lease := testLease("action-a", "req-a", "conf-a")
	applyDirectIPChatGrant(store, "root", lease, "grant_a", "cp-1", nil)
	if !applyDirectIPChatGrant(store, "root", lease, "grant_b", "cp-2", nil) {
		t.Fatal("second approval was not recorded")
	}
	if got := len(store.ListGrants("root")); got != 2 {
		t.Fatalf("approval records = %d, want 2", got)
	}
	if ok, err := store.RevokeGrantInstalledBy("grant_b", "cp-2"); err != nil || !ok {
		t.Fatalf("second installer could not revoke its lease: ok=%v err=%v", ok, err)
	}
	if got := store.ListGrants("root"); len(got) != 1 || got[0].ID != "grant_a" || got[0].OwnerOperationID != "cp-1" {
		t.Fatalf("first approval changed after rollback: %+v", got)
	}
}

func TestDirectIPLeaseRevokeAndForget(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := NewDirectIPCapabilityRuntime(store)
	lease := testLease("action-a", "req-a", "conf-a")
	applyDirectIPChatGrant(store, "root", lease, "grant_a", "cp-1", nil)

	if got, ok := store.FindGrantByID("grant_a"); !ok || got.ChatSessionID != "root" {
		t.Fatalf("FindGrantByID = %+v, %v", got, ok)
	}
	if ok, err := store.RevokeGrant("grant_a"); err != nil || !ok {
		t.Fatalf("revoke reported nothing removed: ok=%v err=%v", ok, err)
	}
	if rt.LeaseCovers("root", lease) {
		t.Fatal("a revoked lease still covered")
	}
	if ok, err := store.RevokeGrant("grant_a"); err != nil || ok {
		t.Fatalf("revoke was not idempotent: ok=%v err=%v", ok, err)
	}

	applyDirectIPChatGrant(store, "root", lease, "grant_b", "cp-2", nil)
	rt.ForgetSession("root")
	if rt.LeaseCovers("root", lease) {
		t.Fatal("a lease survived its task")
	}
	if len(store.ListGrants("")) != 0 {
		t.Fatal("a forgotten task left rows in the unqualified list")
	}
}

func TestApprovedDirectIPLeasesOutliveStop(t *testing.T) {
	store := settings.NewMemoryCapabilityGrantStore()
	rt := NewDirectIPCapabilityRuntime(store)
	const leaseCount = 40
	for i := range leaseCount {
		lease := testLease("action-"+string(rune('a'+i%26))+string(rune('0'+i/26)), "req", "conf")
		applyDirectIPChatGrant(store, "root", lease, "grant_"+lease.ActionDigest, "cp", nil)
	}
	rt.ReleaseRun("root")
	if got := len(store.ListGrants("root")); got != leaseCount {
		t.Fatalf("lease count after Stop = %d, want every approved lease", got)
	}
}
