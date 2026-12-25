package settings_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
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

// An entry of the device's approvals that lacks a part it needs, or names a
// policy where a person belongs, is neither dropped nor used: the whole file is
// refused and left as it is.
func TestIncompleteApprovalEntriesStopTheLoad(t *testing.T) {
	const complete = `rules:
  - category: command
    pattern: rm *
    effect: deny
grants:
  - id: allowed-host
    scope: device
    category: host
    pattern: example.test
    title: Allow host
    granted_by_person_id: person-1
`
	load := func(t *testing.T, raw string) error {
		t.Helper()
		global, _, _ := testSettingsPaths(t)
		testutil.FailErr(t, "write approvals", os.WriteFile(global, []byte(raw), 0o600))
		store, err := settings.NewApprovalStoreAt(global)
		if err == nil && (len(store.GlobalGrants()) != 1 || len(store.OverlayRules()) != 1) {
			t.Errorf("loaded rules %+v and grants %+v, want one of each", store.OverlayRules(), store.GlobalGrants())
		}
		after, readErr := os.ReadFile(global)
		testutil.FailErr(t, "read approvals again", readErr)
		if string(after) != raw {
			t.Error("loading changed the file")
		}
		return err
	}
	testutil.FailErr(t, "load complete entries", load(t, complete))

	lines := strings.Split(complete, "\n")
	for i, line := range lines {
		key, value, found := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "- "), ": ")
		if !found {
			continue
		}
		edits := map[string]string{
			"empty " + key: strings.Replace(line, value, `""`, 1),
		}
		if key == "granted_by_person_id" {
			edits["policy instead of a person"] = "    granted_by_policy: {pack_id: acme-policy, unit_id: approvals/ci, rule_id: allow-host}"
		}
		for name, edited := range edits {
			t.Run(fmt.Sprintf("line %d %s", i+1, name), func(t *testing.T) {
				broken := slices.Clone(lines)
				broken[i] = edited
				if load(t, strings.Join(broken, "\n")) == nil {
					t.Fatal("the incomplete entry was accepted")
				}
			})
		}
	}
}
