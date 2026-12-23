package invariants_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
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
		demoCatalogPair(),
	})
}

func demoCatalogPair() inputPair {
	files := map[string]string{manifestFuncs: "package definition\nfunc RegistryFromDirs() {}\n"}
	for _, key := range []string{"plan@1.0.1", "plan@1.0.0", "security-survey@2.0.1", "recon-pack@1.0.1", "recon-pack@1.0.0", "bugbash@1.1.1", "bugbash@1.1.0", "options@1.0.1", "options@1.0.0"} {
		id, version, _ := strings.Cut(key, "@")
		files[workflowDir+key+"/workflow.yaml"] = "id: " + id + "\nversion: " + version + "\nrequest: {question: Start}\n" + onePhase
	}
	pair := catalogPair("bundled-catalog-ships-the-demo-workflows", strings.TrimSuffix(workflowPack, "/"), 0, "implement@1.0.0", "", strings.Replace(manifestHead, "demo", "implement", 1)+onePhase, files)
	pair.input = workflowDir + "implement/workflow.yaml"
	return pair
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
