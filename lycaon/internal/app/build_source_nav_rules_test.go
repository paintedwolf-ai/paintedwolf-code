package app

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/pkg/api"
)

// The files a rule keeps from the agent are marked before anything reads them,
// and what was made under other rules is no longer shown.
func TestSourceNavigationFollowsThePathRulesInForce(t *testing.T) {
	roots := []projectroot.RootRef{{ID: "root-a", Path: t.TempDir(), IsPrimary: true}}
	var layers settings.ApprovalRuleLayers
	provider := workspaceManifestProvider{
		getSession: func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: "proj-1"}, nil
		},
		getRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(context.Context, string, []sourcecatalog.Root) sourcecatalog.Snapshot {
			return sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Revision: 1, Entries: []sourcecatalog.Entry{
				{RootID: "root-a", Path: "api/x.go", Size: 64}, {RootID: "root-a", Path: "internal/private/y.go", Size: 64},
			}}
		},
		readPathRules: func(_ context.Context, projectID, projectDir string) settings.ReadPathRules {
			if projectID != "proj-1" || projectDir != roots[0].Path {
				t.Errorf("rules asked for project %q in %q", projectID, projectDir)
			}
			return layers.ReadPathRules(true)
		},
	}
	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{SessionID: "sess-1", ProjectID: "proj-1"})

	before, ok := provider.SnapshotManifest(ctx, "root-a", "primary")
	if !ok || before.Files[0].Withheld || before.Files[1].Withheld || !provider.AllowReachSummary(ctx, before) {
		t.Fatalf("files withheld without a rule: ok=%v %+v", ok, before)
	}
	layers.Project = []settings.ApprovalRule{{Category: settings.ApprovalCategoryPath, Pattern: "internal/private/**", Effect: settings.ApprovalEffectDeny}}
	after, ok := provider.SnapshotManifest(ctx, "root-a", "primary")
	if !ok || after.Files[0].Withheld || !after.Files[1].Withheld || after.Files[1].ReadBytes != nil {
		t.Fatalf("the rule did not reach the manifest: ok=%v %+v", ok, after)
	}
	if provider.AllowReachSummary(ctx, before) || !provider.AllowReachSummary(ctx, after) {
		t.Fatal("a count must be shown only under the rules it was made with")
	}
	for made, want := range map[string]bool{before.PathRules: false, after.PathRules: true} {
		view := outputviews.View{SessionID: "sess-1", ProjectID: "proj-1", OccurrenceKey: reachAuthority("root-a", roots[0].Path, made) + "list"}
		if got, err := provider.authorizeReach(ctx, view); err != nil || got != want {
			t.Fatalf("list made under rules %q: readable %v (%v), want %v", made, got, err, want)
		}
	}
}
