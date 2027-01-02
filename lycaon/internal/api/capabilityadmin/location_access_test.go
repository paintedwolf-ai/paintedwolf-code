package capabilityadmin

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

type locationGrantFixture struct {
	hitl.ApprovalGate
	grants []hitl.ApprovalGrant
}

func (f *locationGrantFixture) ListGrants(string) []hitl.ApprovalGrant { return f.grants }

func TestLocationAccessFollowsLiveSavedApprovals(t *testing.T) {
	anchor := t.TempDir()
	file := filepath.Join(anchor, "notes.txt")
	before := time.Now().Add(-time.Hour)
	after := time.Now().Add(time.Hour)
	gate := &locationGrantFixture{grants: []hitl.ApprovalGrant{
		{Scope: hitl.ApprovalGrantScopeProject, ProjectID: "foreign",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: anchor, Path: &pathgrant.Path{Path: anchor, Access: pathgrant.AccessWrite, Tree: true}}},
		{Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "other",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: anchor, Path: &pathgrant.Path{Path: anchor, Access: pathgrant.AccessWrite, Tree: true}}},
		{Scope: hitl.ApprovalGrantScopeDevice, ExpiresAt: &before,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: anchor, Path: &pathgrant.Path{Path: anchor, Access: pathgrant.AccessWrite, Tree: true}}},
		{Scope: hitl.ApprovalGrantScopeProject, ProjectID: "project",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: anchor, Path: &pathgrant.Path{Path: anchor, Access: pathgrant.AccessRead, Tree: true}}},
		{Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "current", ExpiresAt: &after,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: file, Path: &pathgrant.Path{Path: file, Access: pathgrant.AccessWrite}}},
	}}
	inventory := &Inventory{Gate: gate}
	access := inventory.SourceLocationAccess("current", "project", anchor, false)
	if access == nil || access.Mode != "write" || access.Tree || access.Path != file || access.Scope != "chat" || access.ExpiresAt == nil {
		t.Fatalf("saved access = %+v", access)
	}
	// An exact location query on the parent directory must ignore the child file
	// write grant and resolve only the project read grant on anchor itself.
	exactDir := inventory.SourceLocationAccess("current", "project", anchor, true)
	if exactDir == nil || exactDir.Mode != "read" || !exactDir.Tree || exactDir.Scope != "project" || exactDir.Path != anchor {
		t.Fatalf("exact directory access leaked child grant: %+v", exactDir)
	}
	gate.grants = gate.grants[:4]
	access = inventory.SourceLocationAccess("current", "project", file, true)
	if access == nil || access.Mode != "read" || !access.Tree || access.Scope != "project" {
		t.Fatalf("remaining saved access = %+v", access)
	}
	gate.grants = gate.grants[:3]
	if access := inventory.SourceLocationAccess("current", "project", anchor, false); access != nil {
		t.Fatalf("unexpected expired or foreign access: %+v", access)
	}

	// One-use permits do not appear as saved access; device path grants apply across projects.
	gate.grants = []hitl.ApprovalGrant{
		{Scope: hitl.ApprovalGrantScopeOnce, ProjectID: "project",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: anchor, Path: &pathgrant.Path{Path: anchor, Access: pathgrant.AccessWrite, Tree: true}}},
	}
	if access := inventory.SourceLocationAccess("current", "project", anchor, false); access != nil {
		t.Fatalf("one-use permit must not appear as saved location access: %+v", access)
	}
	gate.grants = []hitl.ApprovalGrant{
		{Scope: hitl.ApprovalGrantScopeDevice, ProjectID: "foreign", ExpiresAt: &after,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: anchor, Path: &pathgrant.Path{Path: anchor, Access: pathgrant.AccessRead, Tree: true}}},
	}
	access = inventory.SourceLocationAccess("current", "project", file, true)
	if access == nil || access.Scope != "device" || access.Mode != "read" {
		t.Fatalf("device path grant from another project = %+v, want active device read access", access)
	}
}
