package contract

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func grantWitness() hitl.ApprovalGrantWitness {
	return hitl.ApprovalGrantWitness{FSJailed: true, Egress: hitl.ContainedEgressProxy}
}

func identityGrant(t *testing.T, projectID, projectDir, root string) settings.ApprovalGrant {
	t.Helper()
	root = pathgrant.Canonical(root)
	witness := grantWitness()
	return settings.ApprovalGrant{
		GrantedByPersonID: testutil.HostOwner().ID,
		ID: hitl.ApprovalGrantID(hitl.ApprovalGrantScopeProject,
			hitl.ApprovalGrantCategoryPath, root, "", projectID, witness, nil),
		Scope:       hitl.ApprovalGrantScopeProject,
		Category:    settings.ApprovalCategoryPath,
		Pattern:     root,
		Path:        &pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true},
		ProjectID:   projectID,
		ProjectDir:  projectDir,
		Title:       "Allow writes here",
		Coverage:    root,
		GrantedAt:   time.Now().UTC(),
		ExpiresWhen: "when revoked",
		ReaskWhen:   "security state changes",
		Witness:     witness,
	}
}

func TestDurableGrantSurvivesFolderChanges(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	root := pathgrant.Canonical(filepath.Join(tmp, "cache"))

	for _, folder := range []string{
		filepath.Join(tmp, "original"), // where it was granted
		filepath.Join(tmp, "moved"),    // the root relocated
		"",                             // every folder detached
	} {
		_, err = store.UpsertGlobalGrant(identityGrant(t, "proj-1", folder, root))
		testutil.FailErr(t, "UpsertGlobalGrant", err)
		if rows := store.GlobalGrants(); len(rows) != 1 {
			t.Fatalf("folder %q minted a second row: %+v", folder, rows)
		}
		got := ruleGate.PathGrants("", "proj-1")
		if len(got) != 1 || got[0].Path != root {
			t.Fatalf("grant stopped matching with folder %q: %+v", folder, got)
		}
	}
	if got := ruleGate.PathGrants("", "proj-2"); len(got) != 0 {
		t.Fatalf("project grant reached a different project: %+v", got)
	}
}

func TestDeviceWriteRootIdentityIsCrossProject(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	root := pathgrant.Canonical(filepath.Join(tmp, "cache"))
	empty := hitl.ApprovalGrantID(hitl.ApprovalGrantScopeDevice,
		hitl.ApprovalGrantCategoryPath, root, "", "", hitl.ApprovalGrantWitness{}, nil)
	grant := settings.ApprovalGrant{
		GrantedByPersonID: testutil.HostOwner().ID,
		ID:                empty, Scope: hitl.ApprovalGrantScopeDevice, Category: settings.ApprovalCategoryPath,
		Pattern: root, Path: &pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true},
		Title: "Allow writes here", Coverage: root,
		GrantedAt: time.Now().UTC(), ExpiresWhen: "when revoked", ReaskWhen: "a different write root is named",
	}
	_, err = store.UpsertGlobalGrant(grant)
	testutil.FailErr(t, "UpsertGlobalGrant", err)
	store.Close()
	store, err = settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "reopen device grant", err)
	defer store.Close()
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	defer ruleGate.Close()
	restored, ok := ruleGate.FindGrantByID(empty)
	if !ok || restored.Predicate.Category != hitl.ApprovalGrantCategoryPath || restored.ProjectID != "" {
		t.Fatalf("device grant after reopen: %+v", restored)
	}
	for _, id := range []string{"proj-1", "proj-2"} {
		got := ruleGate.PathGrants("", id)
		if len(got) != 1 || got[0].Path != root {
			t.Fatalf("device write-root for %s = %+v", id, got)
		}
	}
}

func TestRegrantFromAnotherFolderReplacesTheSameRow(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	root := filepath.Join(tmp, "cache")

	created, err := store.UpsertGlobalGrant(identityGrant(t, "proj-1", filepath.Join(tmp, "before"), root))
	testutil.FailErr(t, "first grant", err)
	if !created {
		t.Fatal("first grant was not created")
	}
	created, err = store.UpsertGlobalGrant(identityGrant(t, "proj-1", filepath.Join(tmp, "after"), root))
	testutil.FailErr(t, "regrant", err)
	if created {
		t.Fatal("a folder change minted a second row for the same authority")
	}
	if got := store.GlobalGrants(); len(got) != 1 {
		t.Fatalf("saved approvals hold %d rows for one authority: %+v", len(got), got)
	}
}
