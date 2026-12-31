package settings

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestDeviceGrantReachMatchesRealGateEnforcementAcrossEveryCategory checks every
// category in hitl.AllApprovalGrantCategorySpecs against the real gate matcher
// and Reach() for device grants both with and without an originating project.
// Adding a new category to the registry without adding a row here fails the test.
func TestDeviceGrantReachMatchesRealGateEnforcementAcrossEveryCategory(t *testing.T) {
	type expectation struct {
		// reusable false marks internal/one-use categories never listed as leases.
		reusable      bool
		withProjInA   bool
		withProjInB   bool
		withProjReach api.ApprovalGrantReach
		noProjInB     bool
		noProjReach   api.ApprovalGrantReach
	}

	table := map[hitl.ApprovalGrantCategory]expectation{
		hitl.ApprovalGrantCategoryTool:                {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryCommand:             {reusable: false},
		hitl.ApprovalGrantCategoryMCP:                 {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryPath:                {reusable: true, withProjInA: true, withProjInB: true, withProjReach: api.ApprovalGrantReachAllProjects, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryHostResource:        {reusable: true, withProjInA: true, withProjInB: true, withProjReach: api.ApprovalGrantReachAllProjects, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryHost:                {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryAgentPolicy:         {reusable: true, withProjInA: false, withProjInB: false, withProjReach: api.ApprovalGrantReachChat, noProjInB: false, noProjReach: api.ApprovalGrantReachChat},
		hitl.ApprovalGrantCategoryExecutionCapability: {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategorySocketPath:          {reusable: true, withProjInA: true, withProjInB: true, withProjReach: api.ApprovalGrantReachAllProjects, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategorySocketCapability:    {reusable: true, withProjInA: true, withProjInB: true, withProjReach: api.ApprovalGrantReachAllProjects, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryDirectIP:            {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryLocalPort:           {reusable: true, withProjInA: true, withProjInB: true, withProjReach: api.ApprovalGrantReachAllProjects, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategorySecret:              {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: false, noProjReach: api.ApprovalGrantReachProject},
		hitl.ApprovalGrantCategorySecretRedact:        {reusable: true, withProjInA: true, withProjInB: true, withProjReach: api.ApprovalGrantReachAllProjects, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryActionSet:           {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryPackageCoordinate:   {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: false, noProjReach: api.ApprovalGrantReachProject},
		hitl.ApprovalGrantCategoryEgressCommand:       {reusable: true, withProjInA: true, withProjInB: false, withProjReach: api.ApprovalGrantReachProject, noProjInB: true, noProjReach: api.ApprovalGrantReachAllProjects},
		hitl.ApprovalGrantCategoryControlPlane:        {reusable: false},
		hitl.ApprovalGrantCategoryTrustDestination:    {reusable: false},
	}

	specs := hitl.AllApprovalGrantCategorySpecs()
	seen := make(map[hitl.ApprovalGrantCategory]bool, len(specs))
	for _, spec := range specs {
		seen[spec.Category] = true
		want, ok := table[spec.Category]
		if !ok {
			t.Fatalf("category %q in hitl registry is missing from exhaustive reach table", spec.Category)
		}
		if want.reusable != spec.Reusable {
			t.Fatalf("category %q reusable=%v in table, want %v from registry", spec.Category, want.reusable, spec.Reusable)
		}
		if !want.reusable {
			continue
		}
		t.Run(string(spec.Category), func(t *testing.T) {
			checkCategoryReach(t, spec.Category, "proj-a", "proj-a", want.withProjInA, want.withProjReach)
			checkCategoryReach(t, spec.Category, "proj-a", "proj-b", want.withProjInB, want.withProjReach)
			checkCategoryReach(t, spec.Category, "", "proj-b", want.noProjInB, want.noProjReach)
		})
	}
	for cat := range table {
		if !seen[cat] {
			t.Fatalf("stale category %q in test table not present in hitl registry", cat)
		}
	}
}

func checkCategoryReach(
	t *testing.T,
	category hitl.ApprovalGrantCategory,
	grantProjectID, actionProjectID string,
	wantCovered bool,
	wantReach api.ApprovalGrantReach,
) {
	t.Helper()
	future := time.Now().UTC().Add(24 * time.Hour)
	witness := hitl.ApprovalGrantWitness{FSJailed: true, Egress: hitl.ContainedEgressProxy}

	grant := hitl.ApprovalGrant{
		ID:                "reach-" + string(category),
		Scope:             hitl.ApprovalGrantScopeDevice,
		ProjectID:         grantProjectID,
		Predicate:         hitl.ApprovalGrantPredicate{Category: category, Pattern: "example"},
		GrantedAt:         time.Now().UTC(),
		ExpiresAt:         &future,
		Witness:           witness,
		GrantedByPersonID: testutil.HostOwner().ID,
	}

	if gotReach := grant.Reach(); gotReach != wantReach {
		t.Fatalf("%s (grantProj=%q): Reach() = %q, want %q", category, grantProjectID, gotReach, wantReach)
	}

	// Verify the real gate matcher agrees with Reach() and AppliesInProject().
	var gotCovered bool
	switch category {
	case hitl.ApprovalGrantCategoryHost:
		grant.Predicate.Pattern = "example.org"
		action := hitl.ProposedAction{
			Scope:      hitl.ActionScope{ProjectID: actionProjectID},
			Invocation: hitl.ActionInvocation{Tool: hitl.NetworkEgressTool, Args: map[string]any{"host": "example.org"}},
			Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
		}
		gotCovered = grantMatchesAction(grant, action)
	case hitl.ApprovalGrantCategoryMCP:
		grant.Predicate.Pattern = "srv/tool"
		action := hitl.ProposedAction{
			Scope:      hitl.ActionScope{ProjectID: actionProjectID},
			Invocation: hitl.ActionInvocation{Tool: "mcp__srv__tool"},
			Resources:  hitl.ActionResources{ApprovalCategory: string(ApprovalCategoryMCP), ApprovalSubject: "srv/tool"},
		}
		gotCovered = grantMatchesAction(grant, action)
	case hitl.ApprovalGrantCategoryTool:
		grant.Predicate.Pattern = "read"
		action := hitl.ProposedAction{
			Scope:      hitl.ActionScope{ProjectID: actionProjectID},
			Invocation: hitl.ActionInvocation{Tool: "read"},
		}
		gotCovered = grantMatchesAction(grant, action)
	case hitl.ApprovalGrantCategoryActionSet:
		action := hitl.ProposedAction{
			Scope:      hitl.ActionScope{ProjectID: actionProjectID},
			Invocation: hitl.ActionInvocation{Tool: "read", Args: map[string]any{"path": "/tmp/a"}},
		}
		grant.ExactActionSet = []string{hitl.GrantKey(action).String()}
		gotCovered = grantMatchesAction(grant, action)
	case hitl.ApprovalGrantCategoryEgressCommand:
		grant.Predicate.Pattern = "curl https://example.org"
		action := hitl.ProposedAction{
			Scope:        hitl.ActionScope{ProjectID: actionProjectID},
			Invocation:   hitl.ActionInvocation{Tool: hitl.NetworkEgressTool},
			Presentation: hitl.ActionPresentation{Command: "curl https://example.org"},
		}
		gotCovered = grantMatchesAction(grant, action)
	case hitl.ApprovalGrantCategoryHostResource:
		grant.Predicate.Pattern = "audio.input"
		durable := []ApprovalGrant{{
			ID: grant.ID, Scope: grant.Scope, Category: ApprovalCategoryHostResource, Pattern: "audio.input",
			ProjectID: grantProjectID, ExpiresAt: &future,
		}}
		action := hitl.ProposedAction{
			Scope:     hitl.ActionScope{ProjectID: actionProjectID},
			Resources: hitl.ActionResources{HostResources: []string{"audio.input"}},
		}
		gotCovered = hostResourceGrantCovers(nil, durable, action)
	case hitl.ApprovalGrantCategoryPath:
		root := filepath.Join(t.TempDir(), "out")
		grant.Predicate.Pattern = root
		grant.Predicate.Path = &pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true}
		durable := []ApprovalGrant{{
			ID: grant.ID, Scope: grant.Scope, Category: ApprovalCategoryPath, Pattern: root,
			Path: grant.Predicate.Path, ProjectID: grantProjectID, ExpiresAt: &future,
		}}
		action := hitl.ProposedAction{
			Scope:      hitl.ActionScope{ProjectID: actionProjectID},
			Invocation: hitl.ActionInvocation{Tool: "write_root", Args: map[string]any{"proposed_write_root": root}},
		}
		gotCovered = writeRootGrantCovers(nil, durable, action)
	case hitl.ApprovalGrantCategoryPackageCoordinate:
		pkg := &packageexec.Execution{
			Manager:   "npm",
			Operation: packageexec.OperationDependencyInstall,
			Packages:  []packageexec.Package{{System: "npm", Name: "demo", RequestedVersion: "1.0.0", Status: api.PackageIdentityResolved}},
		}
		pattern := hitl.PackageCoordinatePattern(pkg)
		grant.Predicate.Pattern = pattern
		g := &RuleApprovalGate{}
		cfg := ApprovalConfig{
			Grants: []ApprovalGrant{{
				ID: grant.ID, Scope: grant.Scope, Category: ApprovalCategoryPackageCoordinate, Pattern: pattern,
				ProjectID: grantProjectID, ExpiresAt: &future,
			}},
		}
		action := hitl.ProposedAction{
			Scope:     hitl.ActionScope{ProjectID: actionProjectID},
			Execution: hitl.ActionExecution{PackageExecution: pkg},
		}
		gotCovered = g.actionPackageLeaseCovers(cfg, action)
	case hitl.ApprovalGrantCategoryAgentPolicy:
		grant.Predicate.Pattern = agentPolicySurfacesPrefix + "instructions"
		action := hitl.ProposedAction{Scope: hitl.ActionScope{ProjectID: actionProjectID}}
		gotCovered = agentPolicyGrantApplies(grant, action, gate.PostureBalanced, "instructions", "/tmp/CLAUDE.md")
	case hitl.ApprovalGrantCategoryLocalPort:
		lp := &hitl.LocalPort{Port: 8080, Connect: true}
		store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "NewApprovalStoreAt", err)
		_, err = store.UpsertGlobalGrant(ApprovalGrant{
			ID: grant.ID, Scope: grant.Scope, Category: ApprovalCategoryLocalPort, Pattern: lp.Pattern(),
			Title: "Local port 8080", LocalPort: lp, ProjectID: grantProjectID, ExpiresAt: &future, GrantedByPersonID: testutil.HostOwner().ID,
		})
		testutil.FailErr(t, "UpsertGlobalGrant local_port", err)
		g := &RuleApprovalGate{store: store}
		gotCovered = len(g.PortGrants("", actionProjectID)) == 1
	case hitl.ApprovalGrantCategorySecret:
		fp := secretmatch.SecretFingerprint("sha256:secret-fp")
		recipients := []secretmatch.Recipient{{ID: "dest-1", Surface: secretmatch.SurfaceModel, Label: "Destination 1", Kind: secretmatch.DestinationModelProvider}}
		store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "NewApprovalStoreAt", err)
		_, err = store.UpsertGlobalGrant(ApprovalGrant{
			ID: grant.ID, Scope: hitl.ApprovalGrantScopeProject, Category: ApprovalCategorySecret,
			Title:     "Secret release",
			Pattern:   secretmatch.FingerprintDigest([]secretmatch.SecretFingerprint{fp}),
			ProjectID: grantProjectID, ExpiresAt: &future,
			GrantedByPersonID:  testutil.HostOwner().ID,
			SecretFingerprints: []string{string(fp)},
			SecretRecipients:   recipients,
			Witness:            hitl.SecretReleaseWitness(recipients),
		})
		if grantProjectID == "" {
			if err == nil {
				t.Fatal("UpsertGlobalGrant secret without project succeeded, want rejection")
			}
			gotCovered = false
		} else {
			testutil.FailErr(t, "UpsertGlobalGrant secret", err)
			g := &RuleApprovalGate{store: store}
			gotCovered = g.SecretFingerprintsCovered("", actionProjectID, "dest-1", string(secretmatch.SurfaceModel), []string{string(fp)})
		}
	case hitl.ApprovalGrantCategorySecretRedact:
		fp := secretmatch.SecretFingerprint("sha256:redact-fp")
		g := &RuleApprovalGate{
			store: &ApprovalStore{
				global: &ApprovalConfig{
					Grants: []ApprovalGrant{{
						ID: grant.ID, Scope: grant.Scope, Category: ApprovalCategorySecretRedact,
						Pattern:   secretmatch.FingerprintDigest([]secretmatch.SecretFingerprint{fp}),
						ProjectID: grantProjectID, ExpiresAt: &future,
						SecretFingerprints: []string{string(fp)},
					}},
				},
			},
		}
		gotCovered = g.SecretRedactionStanding(actionProjectID, []string{string(fp)})
	default:
		// SocketPath, SocketCapability, ExecutionCapability, DirectIP use GrantScopeApplies.
		action := hitl.ProposedAction{Scope: hitl.ActionScope{ProjectID: actionProjectID}}
		gotCovered = GrantScopeApplies(grant, action)
	}

	if gotCovered != wantCovered {
		t.Fatalf("%s (grantProj=%q, actionProj=%q): real gate covered = %v, want %v (Reach=%q)",
			category, grantProjectID, actionProjectID, gotCovered, wantCovered, wantReach)
	}
	if (wantReach == api.ApprovalGrantReachAllProjects) != (grant.AppliesInProject("proj-b") && grant.AppliesInProject("proj-c")) {
		t.Fatalf("%s (grantProj=%q): Reach=%q disagrees with cross-project AppliesInProject", category, grantProjectID, wantReach)
	}
}

func TestDurableSlotOfferDisablesDeviceGrantWithoutProject(t *testing.T) {
	noProject := hitl.ProposedAction{
		Scope: hitl.ActionScope{SessionID: "chat-only"},
	}
	reuse := gate.Reuse{Shape: gate.ReusePredicate, Scope: gate.ScopeDevice}
	durable := hitl.ApprovalGrantOffer{
		ID:    "device-host",
		Rung:  hitl.ApprovalRungDevice,
		Scope: hitl.ApprovalGrantScopeDevice,
		Grant: hitl.ApprovalGrant{
			Scope:     hitl.ApprovalGrantScopeDevice,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "example.org"},
		},
	}
	got := durableSlotOffer(durable, noProject, reuse)
	if !got.Disabled || got.Note != hitl.NoteNoProjectOpen {
		t.Fatalf("durableSlotOffer without project = disabled:%v note:%q, want disabled:true note:%q",
			got.Disabled, got.Note, hitl.NoteNoProjectOpen)
	}
}
