package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const detectionDir = workflowPack + "security/host/detection-packs/"

func TestDetectionInputs(t *testing.T) {
	const pack = detectionDir + "example/"
	const rule = pack + "rules/example.yml"
	const valid = "title: Example\nid: a1b2c3d4-0000-4000-8000-000000000001\ndescription: Example\nlevel: medium\n" +
		"tags: [lycaon.effect.local]\nlogsource: {product: lycaon, service: tool_exec}\n" +
		"detection: {program: {Image: [example, alias]}, condition: program}\n"
	pair := func(name string, line int, from, to string) inputPair {
		return catalogPair(name, rule, line, "example/example", strings.Replace(valid, from, to, 1), valid, map[string]string{
			pack + "pack.yaml":                 "id: example\nlabel: Example\ndescription: Example\nequivalents: {example: [alias]}",
			"lycaon/internal/extpacks/load.go": "package extpacks\nfunc LoadEffectiveDetectionPacks() {}\n",
			"lycaon/internal/detectionpack/config.go": "package detectionpack\nfunc LoadCatalog() {}\nfunc EffectFromTags() {}\n" +
				"type Pack struct { Equivalents map[string][]string }\nconst TagEffectExternal = \"external\"\nconst TagEffectLocal = \"local\"\nconst TagEffectUnrecoverable = \"unrecoverable\"\n",
		})
	}
	const axis = "detection: {verbs_read: {Image: example}}"
	checkInputs(t, catalogload.Family, []inputPair{
		pair("detection-pack-rules-are-supported", 1, "tool_exec", "unsupported"),
		pair("detection-pack-levels-are-not-inert", 4, "medium", "low"),
		pair("detection-pack-rules-are-gate-shaped", 5, "lycaon.effect.local", "lycaon.effect.local, lycaon.effect.external"),
		pair("detection-pack-level-matches-effect-class", 4, "medium", "high"),
		pair("detection-pack-images-name-no-launchers", 7, "alias", "sudo"),
		pair("detection-pack-equivalence-classes-are-complete", 7, ", alias", ""),
		catalogPair("provider-detection-packs-stay-point-precise", detectionDir+"aws-cli/rules/second.yaml", 1, "verbs_read", axis, strings.Replace(axis, "verbs_read", "verbs_list", 1), map[string]string{
			detectionDir + "aws-cli/rules/first.yml": axis, detectionDir + "azure-cli/rules/first.yml": axis, detectionDir + "gcloud-cli/rules/first.yml": axis,
		}),
	})
}

func TestSandboxNoticeInputs(t *testing.T) {
	files := map[string]string{
		"lycaon/internal/isolation/outcome.go":  "package isolation\nfunc Outcomes() {}\n",
		hintDir + "WEB_SEARCH_HOST_DENIED.yaml": "message: Host denied",
	}
	for _, outcome := range isolation.Outcomes() {
		files[hintDir+outcome.Code.String()+".yaml"] = "message: Isolated"
	}
	pair := catalogPair("sandbox-reject-codes-have-policy-copy", strings.TrimSuffix(workflowPack, "/"), 0, "VERIFY_UNVERIFIABLE", "", "message: Verification failed", files)
	pair.input = hintDir + "VERIFY_UNVERIFIABLE.yaml"
	checkInputs(t, catalogload.Family, []inputPair{pair})
}

func TestStockDetectionInputs(t *testing.T) {
	stock, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	if err != nil {
		t.Fatalf("resolve stock detection packs: %v", err)
	}
	packs, warnings := extpacks.LoadEffectiveDetectionPacks(stock)
	if len(warnings) != 0 {
		t.Fatalf("shipped detection warnings: %v", warnings)
	}
	cat, err := detectionpack.LoadCatalog(detectionpack.Input{ConfigDir: t.TempDir(), Contributed: packs})
	if err != nil {
		t.Fatalf("load detection catalog: %v", err)
	}
	c, err := invariants.Shared()
	if err != nil {
		t.Fatalf("load detection corpus: %v", err)
	}
	if len(cat.Packs) == 0 || len(cat.Packs) != len(c.Glob(workflowPack+"*/host/detection-packs/*/pack.yaml")) {
		t.Fatalf("expected one loaded detection pack per manifest, got %d", len(cat.Packs))
	}
	for _, pack := range cat.Packs {
		for _, rule := range pack.Rules {
			if !rule.Supported {
				t.Errorf("unsupported stock rule %s/%s: %s", pack.ID, rule.Slug, rule.UnsupportedReason)
			}
		}
	}
}
