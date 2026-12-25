package approvals_test

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalGrantsWireProjectionEnforcesInternalBoundary(t *testing.T) {
	wireCats, err := enumvalues.Of[wire.ApprovalGrantCategory]()
	if err != nil {
		t.Fatalf("enumvalues.Of[ApprovalGrantCategory]: %v", err)
	}
	allCats, err := enumvalues.Of[hitl.ApprovalGrantCategory]()
	if err != nil {
		t.Fatalf("enumvalues.Of[hitl.ApprovalGrantCategory]: %v", err)
	}
	now := time.Now().UTC()
	for _, cat := range allCats {
		spec, ok := hitl.ApprovalGrantCategorySpecFor(cat)
		if !ok {
			t.Fatalf("missing spec for category %q", cat)
		}
		grant := hitl.ApprovalGrant{
			ID:            "grant-" + string(cat),
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: "chat-1",
			Predicate: hitl.ApprovalGrantPredicate{
				Category: cat,
				Pattern:  "sample",
			},
			GrantedAt: now,
		}
		rows := approvals.ApprovalGrants([]hitl.ApprovalGrant{grant})
		if slices.Contains(wireCats, wire.ApprovalGrantCategory(cat)) && spec.WireCategory != wire.ApprovalGrantCategory(cat) {
			t.Errorf("public grant %q projects as %q", cat, spec.WireCategory)
		}
		if spec.WireCategory == "" {
			if len(rows) != 0 {
				t.Errorf("internal-only category %q leaked onto wire: %+v", cat, rows)
			}
			continue
		}
		if len(rows) != 1 {
			t.Fatalf("wire category %q produced %d rows, want 1", cat, len(rows))
		}
		if !slices.Contains(wireCats, rows[0].Category) || rows[0].Category != spec.WireCategory {
			t.Errorf("category %q projected to wire %q, want %q", cat, rows[0].Category, spec.WireCategory)
		}
	}

	unknown := hitl.ApprovalGrant{
		ID:            "grant-unknown",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: "undeclared_internal_category",
			Pattern:  "sample",
		},
		GrantedAt: now,
	}
	if rows := approvals.ApprovalGrants([]hitl.ApprovalGrant{unknown}); len(rows) != 0 {
		t.Errorf("undeclared category leaked onto wire: %+v", rows)
	}

	// Verify socket_capability projects onto socket_path on the wire.
	sockCap := hitl.ApprovalGrant{
		ID:            "grant-sock-cap",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategorySocketCapability,
			Pattern:  "/tmp/test.sock", Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{{ApprovedPath: "/tmp/test.sock", ResolvedPath: "/tmp/test.sock"}}},
		},
		GrantedAt: now,
	}
	rows := approvals.ApprovalGrants([]hitl.ApprovalGrant{sockCap})
	if len(rows) != 1 || rows[0].Category != wire.ApprovalGrantCategorySocketPath {
		t.Fatalf("socket_capability wire projection = %+v, want category=%q", rows, wire.ApprovalGrantCategorySocketPath)
	}
}
