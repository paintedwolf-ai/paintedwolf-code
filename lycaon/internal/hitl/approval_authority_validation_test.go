package hitl

import (
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
)

func TestAuthorityDirectoryCreationNamesAnApprovedWriteRoot(t *testing.T) {
	const root = "/outside/new-dir"
	creation := ApprovedWriteRootCreation{Path: root, ParentIdentity: "dev:1/ino:2"}
	writeGrant := func(access pathgrant.Access, path string) *ApprovalGrant {
		return &ApprovalGrant{ID: "grant_dir", Scope: ApprovalGrantScopeProject, ProjectID: "p", Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryPath, Pattern: path, Path: &pathgrant.Path{Path: path, Access: access, Tree: true},
		}}
	}
	chatRoot := func(dirs ...ApprovedWriteRootCreation) ApprovalAuthorityDelta {
		return ApprovalAuthorityDelta{Kind: AuthorityWriteRootChat, Grant: &ApprovalGrant{ID: "grant_root"}, ChatSessionID: "chat-1",
			WriteRoots: []string{root}, CreateDirectories: dirs}
	}
	generic := func(grant *ApprovalGrant, dirs ...ApprovedWriteRootCreation) ApprovalAuthorityDelta {
		return ApprovalAuthorityDelta{Kind: AuthorityGenericGrant, Grant: grant, CreateDirectories: dirs}
	}
	cases := []struct {
		name  string
		delta ApprovalAuthorityDelta
		ok    bool
	}{
		{"chat write root creates its approved root", chatRoot(creation), true},
		{"chat write root names an unapproved directory", chatRoot(ApprovedWriteRootCreation{Path: "/outside/other", ParentIdentity: "p"}), false},
		{"chat write root needs a parent identity", chatRoot(ApprovedWriteRootCreation{Path: root}), false},
		{"chat write root needs a clean absolute path", chatRoot(ApprovedWriteRootCreation{Path: root + "/../new-dir", ParentIdentity: "p"}), false},
		{"chat write root repeats a directory", chatRoot(creation, creation), false},
		{"generic write grant creates its path", generic(writeGrant(pathgrant.AccessWrite, root), creation), true},
		{"generic read grant cannot create", generic(writeGrant(pathgrant.AccessRead, root), creation), false},
		{"generic grant without a path predicate cannot create", generic(&ApprovalGrant{ID: "grant_dir"}, creation), false},
		{"generic grant names another directory", generic(writeGrant(pathgrant.AccessWrite, "/outside/other"), creation), false},
		{"generic grant repeats a directory", generic(writeGrant(pathgrant.AccessWrite, root), creation, creation), false},
		{"other authority cannot create", ApprovalAuthorityDelta{Kind: AuthorityCurrentAction, CreateDirectories: []ApprovedWriteRootCreation{creation}}, false},
		{"generic path predicate needs the path category", generic(&ApprovalGrant{ID: "g", Predicate: ApprovalGrantPredicate{
			Category: "host", Path: &pathgrant.Path{Path: root, Access: pathgrant.AccessRead},
		}}), false},
		{"generic path predicate needs a valid access", generic(&ApprovalGrant{ID: "g", Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: root, Access: "list"},
		}}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.delta.validate(); (err == nil) != tc.ok {
				t.Fatalf("validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
