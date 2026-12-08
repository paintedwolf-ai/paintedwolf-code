package hitl

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
)

func TestWriteRootDirectoryCreationNamesExactApprovedRoot(t *testing.T) {
	writePath := func(path string, access pathgrant.Access) *ApprovalGrant {
		return &ApprovalGrant{ID: "g", Scope: ApprovalGrantScopeChat, Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: path, Access: access}}}
	}
	dir := func(path, parent string) ApprovedWriteRootCreation {
		return ApprovedWriteRootCreation{Path: path, ParentIdentity: parent}
	}
	cases := []struct {
		name  string
		delta ApprovalAuthorityDelta
		want  string
	}{
		{"chat root accepted", ApprovalAuthorityDelta{Kind: AuthorityWriteRootChat, WriteRoots: []string{"/w/a"},
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a", "dev:1")}}, ""},
		{"chat root not approved", ApprovalAuthorityDelta{Kind: AuthorityWriteRootChat, WriteRoots: []string{"/w/a"},
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/b", "dev:1")}}, "exact approved write root"},
		{"chat root repeated", ApprovalAuthorityDelta{Kind: AuthorityWriteRootChat, WriteRoots: []string{"/w/a"},
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a", "dev:1"), dir("/w/a", "dev:1")}}, "exact approved write root"},
		{"chat root without parent", ApprovalAuthorityDelta{Kind: AuthorityWriteRootChat, WriteRoots: []string{"/w/a"},
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a", " ")}}, "exact approved write root"},
		{"generic write grant accepted", ApprovalAuthorityDelta{Kind: AuthorityGenericGrant, Grant: writePath("/w/a", pathgrant.AccessWrite),
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a", "dev:1")}}, ""},
		{"generic grant other path", ApprovalAuthorityDelta{Kind: AuthorityGenericGrant, Grant: writePath("/w/a", pathgrant.AccessWrite),
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a/../b", "dev:1")}}, "exact approved write root"},
		{"generic read grant", ApprovalAuthorityDelta{Kind: AuthorityGenericGrant, Grant: writePath("/w/a", pathgrant.AccessRead),
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a", "dev:1")}}, "write path predicate"},
		{"other authority", ApprovalAuthorityDelta{Kind: AuthorityCurrentAction,
			CreateDirectories: []ApprovedWriteRootCreation{dir("/w/a", "dev:1")}}, "cannot create"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.delta.validateFields()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validateFields() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateFields() = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGenericGrantPathPredicateMustBeComplete(t *testing.T) {
	delta := ApprovalAuthorityDelta{Kind: AuthorityGenericGrant, Grant: &ApprovalGrant{ID: "g", Scope: ApprovalGrantScopeChat,
		Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: " "}}}}
	if err := delta.validate(); err == nil || !strings.Contains(err.Error(), "path predicate is invalid") {
		t.Fatalf("validate() = %v, want invalid path predicate", err)
	}
}

func TestRecordChatGrantRequiresIdentity(t *testing.T) {
	if err := (*ApprovalAuthority)(nil).RecordChatGrant(context.Background(), "cp", ApprovalGrant{}); err != nil {
		t.Fatalf("nil authority RecordChatGrant() = %v", err)
	}
	m := &ApprovalAuthority{store: &SQLStore{}}
	for _, grant := range []ApprovalGrant{
		{ID: "g", Scope: ApprovalGrantScopeChat},
		{ID: " ", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat"},
		{ID: "g", ChatSessionID: "chat"},
	} {
		if err := m.RecordChatGrant(context.Background(), "cp", grant); err == nil || !strings.Contains(err.Error(), "identity is incomplete") {
			t.Fatalf("RecordChatGrant(%+v) = %v, want incomplete identity", grant, err)
		}
	}
}
