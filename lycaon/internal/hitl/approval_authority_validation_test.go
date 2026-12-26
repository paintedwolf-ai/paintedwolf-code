package hitl

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAuthorityDirectoryCreationNamesAnApprovedWriteRoot(t *testing.T) {
	const root = "/outside/new-dir"
	creation := ApprovedWriteRootCreation{Path: root, ParentIdentity: "dev:1/ino:2"}
	writeGrant := func(access pathgrant.Access, path string) *ApprovalGrant {
		return &ApprovalGrant{ID: "grant_dir", Scope: ApprovalGrantScopeProject, ProjectID: "p", Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryPath, Pattern: path, Path: &pathgrant.Path{Path: path, Access: access, Tree: true},
		}}
	}
	generic := func(grant *ApprovalGrant, dirs ...ApprovedWriteRootCreation) ApprovalAuthorityDelta {
		return ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: grant, CreateDirectories: dirs}
	}
	cases := []struct {
		name  string
		delta ApprovalAuthorityDelta
		ok    bool
	}{
		{"generic write grant creates its path", generic(writeGrant(pathgrant.AccessWrite, root), creation), true},
		{"generic read grant cannot create", generic(writeGrant(pathgrant.AccessRead, root), creation), false},
		{"generic grant without a path predicate cannot create", generic(&ApprovalGrant{ID: "grant_dir"}, creation), false},
		{"generic grant names another directory", generic(writeGrant(pathgrant.AccessWrite, "/outside/other"), creation), false},
		{"generic grant repeats a directory", generic(writeGrant(pathgrant.AccessWrite, root), creation, creation), false},
		{"other authority cannot create", ApprovalAuthorityDelta{Kind: AuthorityCurrentAction, CreateDirectories: []ApprovedWriteRootCreation{creation}}, false},
		{"generic path predicate needs the path category", generic(&ApprovalGrant{ID: "g", Predicate: ApprovalGrantPredicate{
			Category: "host", Path: &pathgrant.Path{Path: root, Access: pathgrant.AccessRead},
		}}), false},
		{"generic path predicate needs a path", generic(&ApprovalGrant{ID: "g", Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryPath, Path: &pathgrant.Path{Path: " ", Access: pathgrant.AccessRead},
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

func TestValidateTypedGrantPredicateControlPlaneActionSet(t *testing.T) {
	readPlan := ApprovalPlan{
		Subject: ApprovalSubject{
			Kind:    ApprovalSubjectActionSet,
			Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindControlPlaneRead, Label: ".paintedwolf/config.yaml"}},
		},
	}
	writePlan := ApprovalPlan{
		Subject: ApprovalSubject{
			Kind:    ApprovalSubjectActionSet,
			Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindControlPlaneWrite, Label: ".paintedwolf/config.yaml"}},
		},
	}
	readPred := ApprovalGrantPredicate{
		Category: ApprovalGrantCategoryControlPlane,
		ControlPlane: &ApprovalControlPlaneAccess{
			Binding: confine.ControlPlaneAccessBinding{Access: confine.AccessRead},
		},
	}
	writePred := ApprovalGrantPredicate{
		Category: ApprovalGrantCategoryControlPlane,
		ControlPlane: &ApprovalControlPlaneAccess{
			Binding: confine.ControlPlaneAccessBinding{Access: confine.AccessWrite},
		},
	}
	if err := readPlan.validateTypedGrantPredicate(readPred); err != nil {
		t.Fatalf("read plan rejected read predicate: %v", err)
	}
	if err := writePlan.validateTypedGrantPredicate(writePred); err != nil {
		t.Fatalf("write plan rejected write predicate: %v", err)
	}
	if err := readPlan.validateTypedGrantPredicate(writePred); err == nil {
		t.Fatal("read plan accepted write predicate, want mismatch error")
	}
	if err := writePlan.validateTypedGrantPredicate(readPred); err == nil {
		t.Fatal("write plan accepted read predicate, want mismatch error")
	}
}

func TestAuthorityGrantValidatesEgressCommandWorkingDir(t *testing.T) {
	cases := []struct {
		name  string
		grant *ApprovalGrant
		ok    bool
	}{
		{
			name: "egress_command with working_dir is valid",
			grant: &ApprovalGrant{
				ID: "g", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat-1",
				Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryEgressCommand, Pattern: "make deploy", WorkingDir: "/repo/app"},
			},
			ok: true,
		},
		{
			name: "egress_command without working_dir is refused",
			grant: &ApprovalGrant{
				ID: "g", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat-1",
				Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryEgressCommand, Pattern: "make deploy"},
			},
			ok: false,
		},
		{
			name: "non-egress_command with working_dir is refused",
			grant: &ApprovalGrant{
				ID: "g", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat-1",
				Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryHost, Pattern: "example.com", WorkingDir: "/repo/app"},
			},
			ok: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			delta := ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: tc.grant}
			if err := delta.validate(); (err == nil) != tc.ok {
				t.Fatalf("validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
