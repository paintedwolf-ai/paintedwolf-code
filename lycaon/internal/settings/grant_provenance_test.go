package settings_test

import (
	"bytes"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDurableGrantsNameWhoApprovedThem(t *testing.T) {
	global, _, _ := testSettingsPaths(t)
	store, err := settings.NewApprovalStoreAt(global)
	testutil.FailErr(t, "NewApprovalStoreAt", err)

	unnamed := durableGrant(settings.ApprovalCategoryHost, "nobody.example.test", hitl.ApprovalGrantScopeDevice, "")
	unnamed.GrantedByPersonID = " "
	if _, err := store.UpsertGlobalGrant(unnamed); err == nil {
		t.Fatal("a grant nobody approved was persisted")
	}
	_, err = store.UpsertGlobalGrant(durableGrant(settings.ApprovalCategoryHost, "person.example.test", hitl.ApprovalGrantScopeDevice, ""))
	testutil.FailErr(t, "persist a person's grant", err)

	reloaded, err := settings.NewApprovalStoreAt(global)
	testutil.FailErr(t, "reload approvals", err)
	grants := reloaded.GlobalGrants()
	if len(grants) != 1 || grants[0].GrantedByPersonID != testutil.HostOwner().ID {
		t.Fatalf("reloaded grants = %+v, want the person's one", grants)
	}
}

// A saved approval that names a rule instead of a person is neither dropped nor
// used: the whole file is refused and left as it is.
func TestGrantNamingAPolicyStopsTheLoad(t *testing.T) {
	global, _, _ := testSettingsPaths(t)
	store, err := settings.NewApprovalStoreAt(global)
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	_, err = store.UpsertGlobalGrant(durableGrant(settings.ApprovalCategoryHost, "policy.example.test", hitl.ApprovalGrantScopeDevice, ""))
	testutil.FailErr(t, "persist grant", err)

	saved, err := os.ReadFile(global)
	testutil.FailErr(t, "read approvals", err)
	person := []byte("granted_by_person_id: " + testutil.HostOwner().ID)
	policy := []byte("granted_by_policy: {pack_id: acme-policy, unit_id: approvals/ci, rule_id: allow-host}")
	named := bytes.Replace(saved, person, policy, 1)
	if bytes.Equal(named, saved) {
		t.Fatalf("saved approvals do not name the person:\n%s", saved)
	}
	testutil.FailErr(t, "write approvals", os.WriteFile(global, named, 0o600))

	if _, err := settings.NewApprovalStoreAt(global); err == nil {
		t.Fatal("approvals with a grant no person approved were loaded")
	}
	after, err := os.ReadFile(global)
	testutil.FailErr(t, "read approvals again", err)
	if !bytes.Equal(after, named) {
		t.Fatal("refusing the approvals changed the file")
	}
}
