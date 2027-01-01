package toolexecution

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/tools"
)

// everyGrant lists every chat's grants, as the gate does without a chat id.
type everyGrant struct {
	hitl.ApprovalGate
	grants []hitl.ApprovalGrant
}

func (g everyGrant) ListGrants(string) []hitl.ApprovalGrant { return g.grants }

// A path given to one chat answers nothing for another chat, nor for a call
// that belongs to none.
func TestAChatPathAnswersOnlyItsOwnChat(t *testing.T) {
	grant := func(chat, path string) hitl.ApprovalGrant {
		return hitl.ApprovalGrant{
			Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chat, ProjectID: "project", GrantedByPersonID: "person",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessRead}},
		}
	}
	project := grant("", "/project-wide")
	project.Scope = hitl.ApprovalGrantScopeProject
	boundary := &Boundary{
		Approvals:        &Approvals{approvalGate: everyGrant{grants: []hitl.ApprovalGrant{grant("one", "/one"), grant("two", "/two"), project}}},
		pathGrantsSource: func(string, string) []pathgrant.Path { return nil },
	}
	for chat, want := range map[string][]string{
		"":      {"/project-wide"},
		"one":   {"/one", "/project-wide"},
		"two":   {"/two", "/project-wide"},
		"three": {"/project-wide"},
	} {
		tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: chat, ProjectID: "project"}}
		boundary.readPathGrants(&tc)
		var got []string
		for _, path := range tc.Files.AnsweredPaths {
			got = append(got, path.Path)
		}
		if !slices.Equal(got, want) {
			t.Errorf("chat %q is answered for %v, want %v", chat, got, want)
		}
	}
}
