package session

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

const packOnlyCode = "ACME_HOUSE_DENIED"

// A refusal code only an installed pack declares survives the receipt store:
// the recovered tool result raises the pack's code, resolved against the
// session's catalog, with the visibility the pack's row declares.
func TestReconcileKeepsAPackOnlyRefusalCode(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "reconcile-pack-code.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sqlStore := store.NewSQL(database)
	mgr := NewHost(sqlStore, Models{Limits: settings.DefaultSessionLimits()}, nil)
	recorder := invocation.NewSQLRecorder(database)
	mgr.SetInvocationRecorder(recorder)
	root := configlayout.FindModuleRoot()
	surfaces, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "surfaces.yaml"))
	testutil.FailErr(t, "surfaces", err)
	stock, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "stock packs", err)
	desired := extpacks.EmptyDesired()
	desired.Packs = []extpacks.DesiredPack{{ID: "acme/house"}}
	boot := extpacks.Resolve(ctx, extpacks.ResolveInput{Packs: append(stock, packWithPolicy(t)), Desired: desired})
	mgr.SetEffectiveCatalogDeps(root, boot, surfaces)
	mgr.Catalog.SetCatalogViewCache(catalogview.NewCache(root, slog.Default()))
	if _, stockCode := policycode.Resolve(packOnlyCode); stockCode {
		t.Fatalf("%s is a stock code; the case needs a pack-only code", packOnlyCode)
	}
	declared, ok := mgr.Catalog.PolicyCode(ctx, "", packOnlyCode)
	if !ok {
		t.Fatalf("the device catalog does not declare %s", packOnlyCode)
	}

	sess, err := sqlStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract is not declared")
	}
	testutil.FailErr(t, "append call", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}},
	}))
	rec, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
		AssistantMessageID: "asst", ToolCallID: "call", ToolName: "command",
		Args: map[string]any{}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	_, err = recorder.Settle(ctx, rec.ID, invocation.Settlement{
		Status: api.InvocationStatusRejected, EvidenceKind: "rejection",
		Failure: &api.InvocationFailure{Code: declared.String(), Class: "policy"},
	})
	testutil.FailErr(t, "settle receipt", err)

	testutil.FailErr(t, "reconcile", mgr.Stops.Recovery.ReconcileToolResults(ctx, sess.ID))

	msgs, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	var got *api.ToolResult
	for _, msg := range msgs {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "call" {
			got = msg.ToolResult
		}
	}
	if got == nil || got.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("recovered result = %+v", got)
	}
	if len(got.Codes) != 1 || got.Codes[0] != packOnlyCode || got.UiVisibility != declared.UIVisibility() {
		t.Fatalf("recovered result raises %v at %s, want %s at %s", got.Codes, got.UiVisibility, packOnlyCode, declared.UIVisibility())
	}
}

func packWithPolicy(t *testing.T) extpacks.PackContent {
	t.Helper()
	packRoot := filepath.Join(t.TempDir(), "acme-house")
	manifest := extpacks.Manifest{
		ID:            "acme/house",
		Name:          "house",
		Compatibility: extpacks.ManifestCompatibility{ExtensionAPI: "^1.0.0"},
		Dependencies:  map[string]extpacks.DependencyRequest{"painted-wolf/platform": {Version: "*"}},
	}
	data, err := yaml.Marshal(manifest)
	testutil.FailErr(t, "marshal manifest", err)
	testutil.FailErr(t, "mkdir policy", os.MkdirAll(filepath.Join(packRoot, "policy"), 0o755))
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(packRoot, "extension.yaml"), data, 0o644))
	policy := `spec_version: "1.0"
id: ` + packOnlyCode + `
kind: policy
on: tool.rejected
selector: {}
requires_facts: [paintedwolf.rejection_code]
when: paintedwolf.rejection_code == "` + packOnlyCode + `"
effect: block
x-paintedwolf-category: recoverable
message: A house rule refused this call
what: A house rule refused this call.
`
	testutil.FailErr(t, "write policy", os.WriteFile(filepath.Join(packRoot, "policy", packOnlyCode+".yaml"), []byte(policy), 0o644))
	pack, err := extpacks.InventoryPack(extpacks.Pack{ID: manifest.ID, Root: extpacks.OnDisk(packRoot)}, manifest)
	testutil.FailErr(t, "inventory pack", err)
	return pack
}
