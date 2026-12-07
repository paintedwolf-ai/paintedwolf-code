package settings_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Rendering a path_access plan must not conceal different access authority (I9).
func TestDirectoryPlanRejectsLeaseAuthorityOutsideDisplayedScope(t *testing.T) {
	folder := canonDir(t, t.TempDir())
	file := filepath.Join(folder, "file.go")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{file}},
		Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: t.TempDir(), SessionID: "chat"},
	}
	subj, err := pathgrant.FileToolSubject("read", file, pathgrant.AccessRead, nil)
	testutil.FailErr(t, "FileToolSubject", err)
	for _, mutation := range []string{"write template on read subject", "non-canonical subject", "missing lease path"} {
		t.Run(mutation, func(t *testing.T) {
			plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action, hitl.WithPathDecision(&gate.Decision{Primary: api.GateOutsideRootsRead}))
			testutil.FailErr(t, "PathAccessPlan", err)
			switch mutation {
			case "write template on read subject":
				for i := range plan.Options {
					if plan.Options[i].Kind == hitl.ApprovalOptionLease {
						plan.Options[i].Authority[0].Grant.Predicate.Path.Access = pathgrant.AccessWrite
						break
					}
				}
			case "non-canonical subject":
				plan.PathSubjects[0].Path = folder + string(filepath.Separator) + "." + string(filepath.Separator) + "file.go"
			case "missing lease path":
				for i := range plan.Options {
					if plan.Options[i].Kind == hitl.ApprovalOptionLease {
						plan.Options[i].Authority[0].Grant.Predicate.Path = nil
						break
					}
				}
			}
			if plan.Validate() == nil {
				t.Fatal("path_access plan validation admitted mismatched authority")
			}
		})
	}
}

func TestBroadAttachedRootsRetainSensitiveReadReview(t *testing.T) {
	keys, err := detectionpack.BundledKeyMaterialPaths()
	testutil.FailErr(t, "load key-material pack", err)
	stores, err := detectionpack.BundledCredentialStorePaths()
	testutil.FailErr(t, "load credential-store pack", err)
	prevKeys := confine.SetKeyMaterialPathsSource(func() []string { return keys })
	prevStores := confine.SetCredentialStorePathsSource(func() []string { return stores })
	t.Cleanup(func() {
		confine.SetKeyMaterialPathsSource(prevKeys)
		confine.SetCredentialStorePathsSource(prevStores)
	})
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approvals", err)
	testutil.FailErr(t, "use balanced posture", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureBalanced}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load locations", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	review := settings.NewRuleApprovalGate(store, sources)
	for _, root := range []string{home(t), filepath.VolumeName(home(t)) + string(filepath.Separator)} {
		for _, path := range []string{filepath.Join(home(t), ".aws", "credentials"), filepath.Join(home(t), ".ssh", "id_ed25519")} {
			action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{path}}, Scope: hitl.ActionScope{ProjectID: "project", ProjectDir: root, SessionID: "chat"}}
			result, err := review.Evaluate(context.Background(), action)
			testutil.FailErr(t, "review protected read inside broad root", err)
			if !result.Required() || result.Decision.Primary != api.GateSensitiveLocation {
				t.Fatalf("root %q concealed protected read %q: %+v", root, path, result)
			}
			wantPath := pathgrant.Canonical(path)
			for _, offer := range review.GrantOffers(action, result) {
				access := offer.Grant.Predicate.Path
				if access == nil || access.Tree || access.Access != pathgrant.AccessRead || access.Path != wantPath {
					t.Fatalf("protected read authority widened: %+v", offer)
				}
			}
		}
	}
}
