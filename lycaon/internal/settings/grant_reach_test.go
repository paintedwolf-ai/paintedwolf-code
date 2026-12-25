//go:build linux || darwin

package settings

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every reader of saved device approvals finds a grant in exactly the projects
// its card or Settings named, also a grant saved before the kind decided that.
func TestDeviceGrantsHoldWhereTheirReachSays(t *testing.T) {
	const here, elsewhere = "project-a", "project-b"
	file := pathgrant.Canonical(t.TempDir()) + "/notes.txt"
	type reader struct {
		grant ApprovalGrant
		holds func(g *RuleApprovalGate, projectID string) bool
	}
	scoped := func(action hitl.ProposedAction, projectID string) hitl.ProposedAction {
		action.Scope = hitl.ActionScope{SessionID: "chat", ProjectID: projectID, ProjectDir: "/tmp/" + projectID}
		return action
	}
	mcp := registeredMCPAction()
	egress := requestEgressAction("docs.example.com")
	port := hitl.LocalPort{Port: 4321, Connect: true}
	readers := map[hitl.ApprovalGrantCategory]reader{
		hitl.ApprovalGrantCategoryMCP: {ApprovalGrant{Pattern: mcp.Resources.ApprovalSubject, Witness: hitl.BoundaryWitness(mcp.Execution.Contained)}, func(g *RuleApprovalGate, projectID string) bool {
			return g.GrantCovers(scoped(mcp, projectID))
		}},
		hitl.ApprovalGrantCategoryHost: {ApprovalGrant{Pattern: "docs.example.com", Witness: hitl.BoundaryWitness(egress.Execution.Contained)}, func(g *RuleApprovalGate, projectID string) bool {
			return g.GrantCovers(scoped(egress, projectID))
		}},
		hitl.ApprovalGrantCategoryHostResource: {ApprovalGrant{Pattern: "docker"}, func(g *RuleApprovalGate, projectID string) bool {
			return g.HostResourceLeaseCovers(scoped(hitl.ProposedAction{Resources: hitl.ActionResources{HostResources: []string{"docker"}}}, projectID))
		}},
		hitl.ApprovalGrantCategoryPath: {ApprovalGrant{Pattern: file, Path: &pathgrant.Path{Path: file, Access: pathgrant.AccessWrite}}, func(g *RuleApprovalGate, projectID string) bool {
			listed := len(g.PathGrants("chat", projectID)) == 1
			action := scoped(hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{file}, ResolvedFiles: []string{file}}}, projectID)
			if matched := grantMatchesAction(g.store.GlobalGrants()[0].ToDomain(), action); matched != listed {
				t.Errorf("in %s the sandbox opens the file = %v, the approval check = %v", projectID, listed, matched)
			}
			return listed
		}},
		hitl.ApprovalGrantCategoryLocalPort: {ApprovalGrant{Pattern: "4321", LocalPort: &port}, func(g *RuleApprovalGate, projectID string) bool {
			return slices.Contains(g.PortGrants("chat", projectID), port)
		}},
		hitl.ApprovalGrantCategorySecretRedact: {ApprovalGrant{Pattern: "fingerprint", SecretFingerprints: []string{"fingerprint"}}, func(g *RuleApprovalGate, projectID string) bool {
			return g.SecretRedactionStanding(projectID, []string{"fingerprint"})
		}},
		hitl.ApprovalGrantCategorySocketPath: {holds: func(g *RuleApprovalGate, projectID string) bool {
			return len(g.store.SocketPathsForProject(projectID)) == 1
		}},
	}

	categories, err := enumvalues.Of[hitl.ApprovalGrantCategory]()
	testutil.FailErr(t, "list approval categories", err)
	for _, category := range categories {
		spec, _ := hitl.ApprovalGrantCategorySpecFor(category)
		if !spec.DeviceRungAllowed && !spec.NamesMachine || spec.WireCategory == "" {
			continue // Never saved as a device approval.
		}
		read, ok := readers[category]
		if !ok {
			t.Errorf("no reader of saved %q device approvals is judged here", category)
			continue
		}
		fromCard := hitl.ApprovalGrant{ProjectID: here, Predicate: hitl.ApprovalGrantPredicate{Category: category}}.ForDevice().ProjectID
		for given, tc := range map[string]struct {
			project    string
			onDisk     bool
			everywhere bool
		}{
			"on a card":                      {project: fromCard, everywhere: spec.NamesMachine},
			"without a project":              {everywhere: true},
			"with a project, by an old card": {project: here, onDisk: true, everywhere: spec.NamesMachine && category != hitl.ApprovalGrantCategoryPath},
		} {
			if tc.onDisk && category == hitl.ApprovalGrantCategorySocketPath {
				continue // A saved service is unavailable until it is captured again.
			}
			t.Run(string(category)+"/given "+given, func(t *testing.T) {
				approvals := ladderGate(t)
				grant := read.grant
				if category == hitl.ApprovalGrantCategorySocketPath {
					store, capture := socketStoreFixture(t)
					approvals.store = store
					grant, _ = capture("service")
				}
				grant.ID, grant.Title, grant.Category, grant.Scope, grant.ProjectID = "saved", "saved", ApprovalCategory(category), hitl.ApprovalGrantScopeDevice, tc.project
				now := time.Now().UTC()
				exp := now.Add(24 * time.Hour)
				grant.GrantedByPersonID, grant.GrantedAt, grant.ExpiresAt = testutil.HostOwner().ID, now, &exp
				if tc.onDisk {
					data, err := yaml.Marshal(ApprovalConfig{Grants: []ApprovalGrant{grant}})
					testutil.FailErr(t, "encode the saved approval", err)
					path := filepath.Join(t.TempDir(), "approvals.yaml")
					testutil.FailErr(t, "write the saved approval", os.WriteFile(path, data, 0o600))
					approvals.store, err = NewApprovalStoreAt(path)
					testutil.FailErr(t, "load the saved approval", err)
				} else {
					_, err := approvals.store.UpsertGlobalGrant(grant)
					testutil.FailErr(t, "save device approval", err)
				}

				saved := approvals.store.GlobalGrants()
				if len(saved) != 1 {
					t.Fatalf("saved approvals = %+v", saved)
				}
				if shown := saved[0].ToDomain().Reach() == api.ApprovalGrantReachEveryProject; shown != tc.everywhere {
					t.Errorf("shown as holding in every project = %v, want %v", shown, tc.everywhere)
				}
				if !read.holds(approvals, here) {
					t.Errorf("does not hold in %s", here)
				}
				if held := read.holds(approvals, elsewhere); held != tc.everywhere {
					t.Errorf("holds in %s = %v, want %v", elsewhere, held, tc.everywhere)
				}
			})
		}
	}
}

// A device offer states the reach its grant will have once it is saved.
func TestDeviceOffersAreGivenByTheirKind(t *testing.T) {
	action := hitl.ProposedAction{Scope: hitl.ActionScope{SessionID: "chat", ProjectID: "project-a", ProjectDir: "/tmp/project-a"}}
	approvals := ladderGate(t)
	offer := func(category ApprovalCategory, pattern string) hitl.ApprovalGrantOffer {
		return approvals.makeGrantOffer(action, ApprovalRule{Category: category, Pattern: pattern}, hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantWitness{}, "")
	}
	roots := approvals.writeRootOffers(action, t.TempDir(), false, gate.Reuse{Shape: gate.ReusePredicate, Scope: gate.ScopeDevice}, "")
	offers := slices.Concat(roots, []hitl.ApprovalGrantOffer{
		offer(ApprovalCategoryHost, "docs.example.com"),
		offer(ApprovalCategoryMCP, "server.tool"),
		offer(ApprovalCategoryHostResource, "docker"),
	})
	seen := map[hitl.ApprovalGrantCategory]bool{}
	for _, offered := range offers {
		if offered.Scope != hitl.ApprovalGrantScopeDevice {
			continue
		}
		category := offered.Grant.Predicate.Category
		seen[category] = true
		spec, _ := hitl.ApprovalGrantCategorySpecFor(category)
		if !offered.Grant.HoldsIn("project-a") || offered.Grant.HoldsIn("project-b") != spec.NamesMachine {
			t.Errorf("%s: a card gives %+v", category, offered.Grant)
		}
		if offered.ID != offered.Grant.ID || offered.Coverage != offered.Grant.Coverage {
			t.Errorf("%s: the offer %q (%s) differs from what it grants", category, offered.Coverage, offered.ID)
		}
	}
	for _, category := range []hitl.ApprovalGrantCategory{hitl.ApprovalGrantCategoryPath, hitl.ApprovalGrantCategoryHost, hitl.ApprovalGrantCategoryMCP, hitl.ApprovalGrantCategoryHostResource} {
		if !seen[category] {
			t.Errorf("no device offer for %s", category)
		}
	}
}

// Empty or unknown grant scopes never match an action.
func TestGrantScopeAppliesRejectsEmptyAndUnknownScopes(t *testing.T) {
	action := hitl.ProposedAction{Scope: hitl.ActionScope{SessionID: "chat-1", ProjectID: "proj-1"}}
	for _, scope := range []hitl.ApprovalGrantScope{"", "unknown", hitl.ApprovalGrantScopeOnce} {
		grant := hitl.ApprovalGrant{Scope: scope, ProjectID: "proj-1", ChatSessionID: "chat-1"}
		if GrantScopeApplies(grant, action) {
			t.Errorf("GrantScopeApplies(%q) = true, want false", scope)
		}
		emptyAction := hitl.ProposedAction{}
		emptyGrant := hitl.ApprovalGrant{Scope: scope}
		if GrantScopeApplies(emptyGrant, emptyAction) {
			t.Errorf("GrantScopeApplies(%q) with empty project/chat = true, want false", scope)
		}
	}
}
