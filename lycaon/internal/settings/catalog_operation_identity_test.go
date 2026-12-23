package settings_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A program stage running as its catalog command's own execution is decided
// from its catalog form under every tool and operation name in the native
// manifest: unconfined, it asks on the unobserved channel exactly when its
// form launches a process, whichever registry name it carries.
func TestCatalogOperationsNeverTakeARegistryToolsProcessFacts(t *testing.T) {
	stageBundledApprovals(t, nil)
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read catalog", err)
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "native tool manifest", err)
	registryTools := append(manifest.AllTools(), manifest.AllOperations()...)
	slices.Sort(registryTools)
	registryTools = slices.Compact(registryTools)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "approval store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	project := t.TempDir()
	decide := func(name string, operation *hitl.CatalogOperation) *hitl.ApprovalResult {
		res, err := approvalGate.Evaluate(context.Background(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: name, CatalogOperation: operation, NativePathTargets: []hitl.NativePathTarget{}},
			Scope:      hitl.ActionScope{ProjectDir: project},
		})
		testutil.FailErr(t, "evaluate "+name, err)
		return res
	}
	launchers := 0
	for _, spec := range catalog.Commands {
		definition, err := toolcontract.CatalogCommandOperation(spec, catalog.Language.Limits)
		testutil.FailErr(t, "catalog operation "+spec.Name, err)
		operation := hitl.CatalogOperationOf(definition)
		if operation == nil {
			t.Fatalf("%s: its own catalog execution is not recognized as one", spec.Name)
		}
		if operation.LaunchesProcess {
			launchers++
		}
		for _, name := range append([]string{spec.Name}, registryTools...) {
			res := decide(name, operation)
			asks := res.Gate() == gateGateUnobservedChannel
			if asks != operation.LaunchesProcess {
				t.Errorf("%s carried as %q: unobserved-channel ask %v, catalog form launches a process: %v (%+v)", spec.Name, name, asks, operation.LaunchesProcess, res)
			}
		}
	}
	if launchers == 0 || launchers == len(catalog.Commands) {
		t.Fatalf("%d of %d catalog commands launch a process; the invariant needs both kinds", launchers, len(catalog.Commands))
	}
	// The same unconfined invocation without a catalog form is the registry
	// tool's, and a process-launching tool still asks.
	if decide("command", nil).Gate() != gateGateUnobservedChannel {
		t.Fatal("an unconfined command tool call no longer asks on the unobserved channel")
	}
}
