package toolpolicy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/rules/rulestest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// operationRules are the shipped rules with one rule of the project.
func operationRules(t *testing.T, when string) (OperationRules, *api.Session) {
	t.Helper()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	testutil.FailErr(t, "register rule conditions", rules.RegisterRuleConditions(reg))
	engine := rulestest.BundledEngine(t, reg)
	engine.Overlay = rules.NewProjectRulesOverlay(reg, sessionCatalog{})
	engine.ProjectSettingsApply = func(context.Context, string) bool { return true }
	dir := t.TempDir()
	if when != "" {
		folder := rules.ProjectRulesDir(dir)
		testutil.FailErr(t, "create rules folder", os.MkdirAll(folder, 0o755))
		testutil.FailErr(t, "write project rule", os.WriteFile(filepath.Join(folder, "house.yaml"), []byte("rules:\n  - when: "+when+"\n    code: HOUSE\n    message: Not here.\n"), 0o644))
	}
	return NewOperationRules(EngineDeps{Rules: engine}), &api.Session{ID: "s", ProjectID: "p", Posture: api.SessionPostureBuild, WorkspacePath: dir}
}

func refusalCode(err error) policycode.Code {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Code
	}
	return policycode.Code{}
}

// A project's rule holds for a row by what its operation declares, under the
// condition names of today and those a project wrote for the released tools.
func TestAProjectRuleHoldsForEveryOperationWithItsFact(t *testing.T) {
	for when, fact := range map[string]recordrelations.OperationFact{
		"starts_worker":               recordrelations.FactStartsWorker,
		"tool_is_task":                recordrelations.FactStartsWorker,
		"tool_is_delegation":          recordrelations.FactDelegates,
		"proposes_workflow":           recordrelations.FactProposesWorkflow,
		"tool_is_state":               recordrelations.FactProposesWorkflow,
		"tool_is_write":               recordrelations.FactChangesFiles,
		"tool_is_workflow_transition": recordrelations.FactLeavesPhase,
	} {
		engine, sess := operationRules(t, when)
		for _, relation := range recordrelations.All() {
			if relation.Write == nil {
				continue
			}
			for _, op := range relation.Write.Operations {
				err := engine.EvaluateOperation(t.Context(), sess, op, map[string]any{"agent_type": "implementer", "transition_id": "review"})
				if denied := refusalCode(err) == policycode.ApprovalRuleDenied; denied != op.Is(fact) {
					t.Errorf("%s under %q: %v, declared %v", op.ID, when, err, op.Facts)
				}
			}
		}
	}
}

// The shipped rules of the spec posture hold for a row that starts a worker as
// they do for the call it replaces.
func TestTheSpecPostureHoldsForRowsThatStartWorkers(t *testing.T) {
	engine, sess := operationRules(t, "")
	sess.Posture = api.SessionPostureSpec
	op, ok := recordrelations.OperationNamed("workers.insert")
	if !ok {
		t.Fatal("workers cannot be started by a row")
	}
	row := map[string]any{"agent_type": "implementer"}
	if got := refusalCode(engine.EvaluateOperation(t.Context(), sess, op, row)); got != policycode.SpecPostureImplementForbidden {
		t.Errorf("an implementer in the spec posture: %v", got)
	}
	sess.Posture = api.SessionPostureBuild
	testutil.FailErr(t, "an implementer in the build posture", engine.EvaluateOperation(t.Context(), sess, op, row))
	closed := WithTaskSpawnAllowlist(t.Context(), []string{"critic"})
	if got := refusalCode(engine.EvaluateOperation(closed, sess, op, row)); got != policycode.DisallowedAgent {
		t.Errorf("an agent outside the workflow's list: %v", got)
	}
}
