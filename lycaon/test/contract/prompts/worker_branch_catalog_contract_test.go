package contract

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/releasecontract/releasecontracttest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type branchToolFacts struct {
	retiredNonCommandOp bool
	mutatesOrExecs      bool
	rootIndependent     bool
}

func validateWorkerBranchMembership(catalog map[string]struct{}, facts map[string]branchToolFacts) []string {
	var errs []string
	for name, f := range facts {
		_, inCatalog := catalog[name]
		if f.retiredNonCommandOp {
			if inCatalog {
				errs = append(errs, "retired non-command-operation "+name+" must not require worker branch")
			}
			continue
		}
		if !f.retiredNonCommandOp && !f.rootIndependent && f.mutatesOrExecs && !inCatalog {
			errs = append(errs, "mutating/exec tool "+name+" missing from requires_worker_branch")
		}
		if !f.mutatesOrExecs && inCatalog {
			errs = append(errs, "non-mutating read-only tool "+name+" must not require worker branch")
		}
	}
	slices.Sort(errs)
	return errs
}

// Branch mutations and process tools require branch attachment, derived from
// actual retirement dispositions and mutation/process contracts rather than
// partial name lists or name-prefix heuristics.
func TestWorkerBranchCatalogCoversWriteAndExecDoors(t *testing.T) {
	t.Parallel()
	catalog := map[string]struct{}{}
	for _, name := range workerBranchCatalog(t) {
		catalog[name] = struct{}{}
	}
	rawRetirements, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), "schemas", "agent-public-retirements.json"))
	contractcheck.FailErr(t, "read retirements", err)
	retiredNames, err := releasecontracttest.RetiredToolNames(rawRetirements)
	contractcheck.FailErr(t, "parse retired tools", err)

	// Explicit historic fixtures retained independently of catalog iteration.
	for _, retired := range []string{"edit", "replace_lines", "code_rewrite"} {
		if _, ok := catalog[retired]; ok {
			t.Errorf("requires_worker_branch still includes retired %q", retired)
		}
		if tools.RequiresWorkerBranch(retired) {
			t.Errorf("codegen RequiresWorkerBranch(%q)=true, want false", retired)
		}
	}
	for _, required := range []string{"write", "restore_version", "command", "verify", "terminal_open"} {
		if _, ok := catalog[required]; !ok {
			t.Errorf("requires_worker_branch missing %q", required)
		}
		if !tools.RequiresWorkerBranch(required) {
			t.Errorf("codegen RequiresWorkerBranch(%q)=false", required)
		}
	}

	// Authoritative retirement disposition check: every retired tool that is NOT
	// an active command-backed operation must be absent from requires_worker_branch.
	for _, retired := range retiredNames {
		if toolcontract.IsCommandOperation(retired) {
			continue
		}
		if _, ok := catalog[retired]; ok {
			t.Errorf("requires_worker_branch includes retired non-command-operation %q", retired)
		}
		if tools.RequiresWorkerBranch(retired) {
			t.Errorf("codegen RequiresWorkerBranch(%q)=true for retired non-command-operation", retired)
		}
	}

	// Authoritative contract check: every tool in requires_worker_branch must
	// actually mutate paths/content or spawn processes (never a pure read-only tool),
	// and codegen RequiresWorkerBranch must agree with the manifest.
	for name := range catalog {
		if !tools.RequiresWorkerBranch(name) {
			t.Errorf("codegen RequiresWorkerBranch(%q)=false, want true", name)
		}
		c, ok := toolcontract.Lookup(name)
		if !ok {
			t.Errorf("requires_worker_branch entry %q has no toolcontract", name)
			continue
		}
		mutatesOrExecs := toolcontract.MutatesContent(name) || c.MutatesWorld() || c.Lifecycle != toolcontract.LifecycleReadOnly
		if !mutatesOrExecs {
			t.Errorf("read-only non-mutating tool %q must not require worker branch", name)
		}
	}

	// Synthetic membership checks: future mutating member, extra read-only entry,
	// retired entry, and misleading `list_`-prefixed mutating tool name.
	synthFacts := map[string]branchToolFacts{
		"list_and_delete": {mutatesOrExecs: true},  // misleading list_ prefix, actually mutates -> MUST be required
		"future_writer":   {mutatesOrExecs: true},  // missing future member -> MUST be flagged
		"survey_only":     {mutatesOrExecs: false}, // extra read-only tool -> MUST be flagged
		"retired_legacy":  {retiredNonCommandOp: true},
	}
	synthCatalog := map[string]struct{}{
		"list_and_delete": {},
		"survey_only":     {},
		"retired_legacy":  {},
	}
	gotErrs := validateWorkerBranchMembership(synthCatalog, synthFacts)
	wantErrs := []string{
		"mutating/exec tool future_writer missing from requires_worker_branch",
		"non-mutating read-only tool survey_only must not require worker branch",
		"retired non-command-operation retired_legacy must not require worker branch",
	}
	if !slices.Equal(gotErrs, wantErrs) {
		t.Fatalf("synthetic membership validation = %v, want %v", gotErrs, wantErrs)
	}
}

// A tool with no root to isolate has no branch to claim, and a read-scoped worker
// that calls one would be rejected for isolation it never needed.
func TestWorkerBranchCatalogExcludesRootIndependentTools(t *testing.T) {
	t.Parallel()
	for _, name := range workerBranchCatalog(t) {
		capability, declared := toolcontract.MultiRootOf(name)
		if !declared {
			t.Errorf("worker-branch tool %q has no declared multi-root capability — "+
				"add it to multi_root in native-tools.yaml", name)
			continue
		}
		if capability == toolcontract.MultiRootNone {
			t.Errorf("root-independent tool %q must not require a worker branch", name)
		}
	}
}

// [OAR-EVAL-1] Every intrinsic branch refusal reaches the same anchor, including newly registered tools.
func TestWorkerBranchClaimPolicyConsumesActualRefusals(t *testing.T) {
	contractcheck.FailErr(t, "install anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(contractcheck.RepoRoot(t), "schemas"))
	contractcheck.FailErr(t, "create policy loader", err)
	rules, err := loader.LoadEffectivePolicy()
	contractcheck.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	for _, tool := range append(workerBranchCatalog(t), "future_branch_tool") {
		for _, code := range []string{"WORKER_BRANCH_CLAIM_FAILED", "UNRELATED_REFUSAL"} {
			gc := oar.NewGuardContext()
			gc.Session.SessionID = t.Name() + tool + code
			gc.Invocation.Tool = tool
			gc.ObservedRejectCode, _ = registered.Lookup(code)
			result, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			contractcheck.FailErr(t, "evaluate branch refusal", err)
			if code == "WORKER_BRANCH_CLAIM_FAILED" {
				if result == nil || result.Decision == nil || result.Decision.Code.String() != code || !carriesRuleCopy(result.Decision.Copy) {
					t.Fatalf("%s refusal lost policy: %+v", tool, result)
				}
			} else if result != nil && result.Decision != nil && result.Decision.Code == policycode.WorkerBranchClaimFailed {
				t.Fatalf("%s unrelated refusal selected branch policy", tool)
			}
		}
	}
}

func workerBranchCatalog(t *testing.T) []string {
	t.Helper()
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("nativemanifest.Load: %v", err)
	}
	return cfg.WorkerBranchTools()
}

// carriesRuleCopy reports whether a decision kept the rule's evaluated copy:
// every shipped rule says what happened and why.
func carriesRuleCopy(copy map[string]string) bool {
	for _, member := range []string{"what", "cause"} {
		if copy[member] == "" {
			return false
		}
	}
	return true
}
