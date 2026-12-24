//go:build linux || darwin

package settings

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every reader of saved device approvals finds a grant in exactly the projects
// its reach names, so Settings shows where an approval really holds.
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
	port := hitl.LocalPort{Port: 4321, Connect: true}
	readers := map[hitl.ApprovalGrantCategory]reader{
		hitl.ApprovalGrantCategoryMCP: {ApprovalGrant{Pattern: mcp.Resources.ApprovalSubject}, func(g *RuleApprovalGate, projectID string) bool {
			return g.GrantCovers(scoped(mcp, projectID))
		}},
		hitl.ApprovalGrantCategoryHost: {ApprovalGrant{Pattern: "docs.example.com"}, func(g *RuleApprovalGate, projectID string) bool {
			return g.GrantCovers(scoped(requestEgressAction("docs.example.com"), projectID))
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
		if !spec.DeviceRungAllowed && !spec.DeviceHoldsEverywhere || spec.WireCategory == "" {
			continue // Never saved as a device approval.
		}
		read, ok := readers[category]
		if !ok {
			t.Errorf("no reader of saved %q device approvals is judged here", category)
			continue
		}
		for _, bound := range []string{here, ""} {
			t.Run(string(category)+"/given in "+bound, func(t *testing.T) {
				approvals := ladderGate(t)
				grant := read.grant
				if category == hitl.ApprovalGrantCategorySocketPath {
					store, capture := socketStoreFixture(t)
					approvals.store = store
					grant, _ = capture("service")
				}
				grant.ID, grant.Category, grant.Scope, grant.ProjectID = "saved", ApprovalCategory(category), hitl.ApprovalGrantScopeDevice, bound
				grant.GrantedByPersonID, grant.GrantedAt = testutil.HostOwner().ID, time.Now().UTC()
				_, err := approvals.store.UpsertGlobalGrant(grant)
				testutil.FailErr(t, "save device approval", err)

				everywhere := spec.DeviceHoldsEverywhere || bound == ""
				if shown := grant.ToDomain().Reach() == api.ApprovalGrantReachEveryProject; shown != everywhere {
					t.Errorf("shown as holding in every project = %v, want %v", shown, everywhere)
				}
				if !read.holds(approvals, here) {
					t.Errorf("does not hold in %s", here)
				}
				if held := read.holds(approvals, elsewhere); held != everywhere {
					t.Errorf("holds in %s = %v, want %v", elsewhere, held, everywhere)
				}
			})
		}
	}
}
