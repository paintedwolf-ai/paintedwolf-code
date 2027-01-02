package invariants_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/workflowfixture"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"

	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const (
	workflowPack = configRoot + "packs/painted-wolf/"
	workflowDir  = platformPack + "workflows/"
	manifestHead = "id: demo\nversion: 1.0.0\nrequest: {question: Start}\n"
)

func TestTopologyInputs(t *testing.T) {
	const dir = workflowDir + "_topologies/"
	const mode = "id: example\npattern: pack\nworkspace_mode: "
	const pack = "id: pack-probe\npattern: pack\npack:\n  count: "
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("bundled-topologies-load-with-a-known-workspace-mode", dir+"example.yaml", 1, "example.yaml", mode+"unknown", mode+"shared", nil),
		catalogPair("bundled-fan-out-and-pack-topologies-load", dir+"pack-probe.yaml", 4, "pack-probe", pack+"2", pack+"3", map[string]string{
			dir + "fan-out-recon.yaml":                               "id: fan-out-recon\npattern: fan_out\nfan_out: {subtasks: [a, b, c], max_workers: 3}",
			dir + "default-pipeline.yaml":                            "id: default-pipeline\npattern: pipeline",
			workflowPack + "bugbash/workflows/bugbash/workflow.yaml": manifestHead + "topology: default-pipeline\nphases: [{id: work, activity_label: Working}]",
		}),
	})
}

const (
	demoPath      = workflowDir + "demo/workflow.yaml"
	manifestFuncs = "lycaon/internal/workflow/definition/definition.go"
	parseDecl     = "package definition\nfunc ParseManifestYAML() {}\n"
	onePhase      = "phases:\n  - {id: work, activity_label: Working}\n"
)

func TestWorkflowInputs(t *testing.T) {
	const orphan = manifestHead + onePhase + "  - {id: extra, activity_label: More}\n"
	const posture = manifestHead + onePhase + "initial_posture: "
	const path = manifestHead + onePhase + "rules: [config/"
	const rules = "rules:\n  - id: demo\n    when: "
	const build = hostConfig + "posture-rules/build.yaml"
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("bundled-manifest-phases-reachable", demoPath, 1, "demo@1.0.0", orphan, strings.Replace(orphan, "Working", "Working, next: extra", 1), map[string]string{manifestFuncs: parseDecl}),
		catalogPair("bundled-manifest-postures-are-valid", demoPath, 1, "demo@1.0.0", posture+"plan", posture+"build", map[string]string{
			"lycaon/internal/session/posture/posture.go": "package posture\nfunc ValidSessionPosture() {}\n",
		}),
		catalogPair("workflow-manifest-rules-paths-exist", demoPath, 1, "demo@1.0.0", path+"missing.yaml]", path+"present.yaml]", map[string]string{
			manifestFuncs: "package definition\nfunc ResolveAllManifests() {}\n", configRoot + "present.yaml": "rules: []",
		}),
		catalogPair("bundled-workflows-reference-implemented-predicates", build, 1, "rules[0].demo.when", rules+"{missing: true}", rules+"{posture_is: build}", map[string]string{
			"lycaon/internal/workflow/validation/check.go": "package validation\nfunc ValidateBundled() {}\n",
			demoPath: manifestHead + onePhase,
		}),
		catalogPair("posture-registry-rules-paths-exist", build, 0, "build", "", "rules: []", map[string]string{
			"lycaon/internal/session/profiles/profiles.go": "package profiles\nfunc LoadPostureRegistry() {}\n",
			hostConfig + "posture-rules/spec.yaml":         "rules: []", hostConfig + "posture-rules/orchestrate.yaml": "rules: []",
			hostConfig + "posture-rules/vet.yaml": "rules: []",
		}),
	})
}

func TestPlanRuleInputs(t *testing.T) {
	const rule = "rules:\n  - {id: demo, then: {deny: {code: EXAMPLE, message: Example}}, when: {stub_invalid: true"
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("plan-rules-match-some-plan", hostConfig+"posture-rules/build.yaml", 2, "demo", rule+", stub_valid: true}}", rule+"}}", map[string]string{
			"lycaon/internal/rules/when.go": "package rules\nfunc CanonicalWhenLeaves() {}\nfunc MatchWhen() {}\n",
		}),
	})
}

// The bundled rules refuse research once a run skips it, so a later phase that
// waits for research asks for a call no work can unlock.
func TestPlanRejectionInputs(t *testing.T) {
	const file = workflowPack + "plan/workflows/plan/workflow.yaml"
	const invoked = workflowPack + "implement/workflows/implement/workflow.yaml"
	const gates = "gates: [evidence_passed:plan_review]"
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), name))
		contractcheck.FailErr(t, "read "+name, err)
		return string(data)
	}
	shipped := read(file)
	manifest, err := workflowdef.ParseManifestYAML([]byte(shipped))
	contractcheck.FailErr(t, "parse the plan workflow", err)
	if strings.Count(shipped, gates) != 1 {
		t.Fatalf("%s has no single phase with %q", file, gates)
	}
	rule := invariantstest.Rule(t, catalogload.Family, "plan-rejections-lead-to-an-accepted-call")
	evaluate := func(text string) invariants.Result {
		return invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			file:                                 text,
			invoked:                              read(invoked),
			"lycaon/internal/rules/engine.go":    "package rules\nfunc NewPostureRuleEngine() {}\n",
			"lycaon/internal/conditions/plan.go": "package conditions\nfunc RenderPlanCopy() {}\n",
		}), rule)
	}
	invariantstest.Expect(t, evaluate(shipped), invariantstest.Passes, 0)
	res := evaluate(strings.Replace(shipped, gates, "gates: [research_satisfied, evidence_passed:plan_review]", 1))
	invariantstest.Expect(t, res, invariantstest.Violates, 0)
	key := workflowdef.ManifestKey(manifest.ID, manifest.Version) + ":review:workers.insert repo-researcher"
	invariantstest.ExpectSite(t, res.Violations, file, 1, 0, invariants.ID{Call: "check", Finding: "violation", Key: key})
}

func TestWorkflowPredicateInputs(t *testing.T) {
	const phase = manifestHead + "phases:\n  - {id: work, activity_label: Working, complete_when: "
	const good = phase + "research_satisfied}"
	pairs := []inputPair{
		catalogPair("bundled-workflows-avoid-deferred-scan-stubs", demoPath, 5, "work", phase+"findings_triaged}", good, map[string]string{
			"lycaon/internal/vocabulary/check.go": "package vocabulary\nfunc IsCatalogOnly() {}\n",
		}),
		catalogPair("bundled-manifest-vocabulary-is-registered", demoPath, 5, "work", phase+"unknown}", good, map[string]string{
			manifestFuncs: "package definition\nfunc CollectManifestVocabulary() {}\n",
		}),
	}
	checkInputs(t, catalogload.Family, pairs)
	for _, pair := range pairs {
		t.Run(pair.name+"/loader", func(t *testing.T) {
			var issues workflowdef.PredicateErrors
			if _, err := workflowdef.ParseManifestYAML([]byte(pair.invalid)); !errors.As(err, &issues) || len(issues) != 1 {
				t.Fatalf("expected one predicate load error, got %v", err)
			}
			rule := invariantstest.Rule(t, catalogload.Family, "bundled-manifest-phases-reachable")
			tree := invariantstest.Fixture(t, map[string]string{manifestFuncs: parseDecl, demoPath: pair.invalid})
			invariantstest.Expect(t, invariants.Evaluate(tree, rule), invariantstest.Fails, 0)
		})
	}
}

// The effective catalog also expands templates. Exercise that loader even
// though the rules inspect declarations before expansion and pruning.
func TestStockWorkflowAndHintInputs(t *testing.T) {
	c, err := invariants.Shared()
	if err != nil {
		t.Fatalf("load workflow corpus: %v", err)
	}
	all, err := workflowfixture.AllResolvedManifests()
	if err != nil {
		t.Fatalf("resolve workflow manifests: %v", err)
	}
	for key, m := range all {
		for _, path := range m.Rules {
			if strings.TrimSpace(path) != "" {
				c.Bytes(configRoot + strings.TrimPrefix(strings.TrimSpace(path), "config/"))
			}
		}
		if m.InitialPosture != "" && m.Summary().InitialPosture != m.InitialPosture {
			t.Errorf("workflow %s lost posture %q from its summary", key, m.InitialPosture)
		}
	}
	stock, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("load stock guidance: %v", err)
	}
	// The host resolves tool classes and result visibility when it compiles an entry.
	for code, entry := range stock.HintCodes {
		declared, ok := invariants.HintConfig(c).HintCodes[code]
		if !ok {
			t.Errorf("stock hint %s has no declaration", code)
			continue
		}
		if declared.Selector["x-paintedwolf-tools"] != nil {
			entry.Tools = declared.Tools
		}
		entry.Selector, entry.UIVisibility = declared.Selector, declared.UIVisibility
		if !reflect.DeepEqual(entry, declared) {
			t.Errorf("stock hint %s differs from its declaration", code)
		}
	}
	if got, want := len(stock.HintCodes), len(invariants.HintConfig(c).HintCodes); got != want {
		t.Errorf("stock registry has %d hints, declarations have %d", got, want)
	}
}
