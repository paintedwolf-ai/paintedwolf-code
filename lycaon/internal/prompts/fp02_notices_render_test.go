package prompts_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

// FP02 acceptance: exercise transition into restricted visibility and render
// coordinator-roots-changed and coordinator-root-detach-canceled notices.
func TestFP02NoticesRestrictedVisibilityAndDetachCanceled(t *testing.T) {
	restrictedPath, err := configdir.Root()
	testutil.FailErr(t, "configdir.Root", err)
	if !confine.PathObservationRestricted(restrictedPath) {
		t.Fatalf("expected %q to be observation-restricted", restrictedPath)
	}

	api := projectroot.RootRef{ID: "a", Label: "api", Variable: "api", Path: "/abs/api", IsPrimary: true}
	vault := projectroot.RootRef{ID: "v", Label: "SSH Vault", Variable: "ssh_vault", Path: restrictedPath}

	out := renderRootsChanged(t, []projectroot.RootRef{api}, []projectroot.RootRef{api, vault}, api.ID)
	for _, want := range []string{
		"Folders changed: added $ssh_vault (“SSH Vault”).",
		"  • $api   (session folder; the person calls it “api”)",
		"  • $ssh_vault   (exact item access requires approval; the person calls it “SSH Vault”)",
		"Removed or renamed-away variables no longer resolve; use the folders above.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("restricted-attach notice missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "@") || strings.Contains(out, restrictedPath) || strings.Contains(out, "/abs/api") {
		t.Fatalf("restricted-attach notice leaked @ or host path:\n%s", out)
	}

	// Render coordinator-root-detach-canceled: label in words, no @label.
	reader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "DeclaredReader coordinator", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	canceled, err := engine.RenderKick(context.Background(), reader, "coordinator-root-detach-canceled", map[string]any{
		"label": "web",
		"workers": []map[string]any{
			{"worker": "scout-1", "agent_type": "scout", "reason": "folder removed"},
		},
		"overlays": []map[string]any{},
	})
	testutil.FailErr(t, "render coordinator-root-detach-canceled", err)
	if !strings.Contains(canceled, "Folder removed (“web”) — host canceled bound work:") {
		t.Fatalf("detach-canceled notice = %q", canceled)
	}
	if strings.Contains(canceled, "@web") {
		t.Fatalf("detach-canceled notice must not contain @web:\n%s", canceled)
	}
	t.Logf("ROOTS_CHANGED_RESTRICTED RENDER:\n%s", out)
	t.Logf("DETACH_CANCELED RENDER:\n%s", canceled)
}
