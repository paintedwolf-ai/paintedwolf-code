package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestStructuredCloudCatalogCoversEveryReviewedRule(t *testing.T) {
	t.Parallel()
	paths, err := resolveModulePaths(filepath.Join("..", ".."))
	testutil.FailErr(t, "resolve module paths", err)
	catalog, err := loadStructuredCloudCatalog(paths.structuredCloudMap)
	testutil.FailErr(t, "load structured cloud catalog", err)
	loaded, err := shippedDetectionCatalog()
	testutil.FailErr(t, "load detection catalog", err)

	for _, provider := range catalog.Providers {
		source, ok := loaded.PackByID(provider.SourcePack)
		if !ok {
			t.Fatalf("missing source pack %s", provider.SourcePack)
		}
		resolved, resolveErr := resolveStructuredCloudRules(provider, source)
		testutil.FailErr(t, "resolve "+provider.ID+" mappings", resolveErr)
		if len(resolved) != len(source.Rules) {
			t.Fatalf("%s resolved=%d source=%d", provider.ID, len(resolved), len(source.Rules))
		}
	}
}

func TestStructuredCloudCatalogRejectsMissingReviewedRule(t *testing.T) {
	t.Parallel()
	paths, err := resolveModulePaths(filepath.Join("..", ".."))
	testutil.FailErr(t, "resolve module paths", err)
	catalog, err := loadStructuredCloudCatalog(paths.structuredCloudMap)
	testutil.FailErr(t, "load structured cloud catalog", err)
	loaded, err := shippedDetectionCatalog()
	testutil.FailErr(t, "load detection catalog", err)
	provider := catalog.Providers[0]
	provider.Rules = provider.Rules[:len(provider.Rules)-1]
	source, _ := loaded.PackByID(provider.SourcePack)
	_, err = resolveStructuredCloudRules(provider, source)
	if err == nil || !strings.Contains(err.Error(), "has no structured operation mapping") {
		t.Fatalf("missing mapping error=%v", err)
	}
}

func TestStructuredCloudOutputDeterministic(t *testing.T) {
	t.Parallel()
	paths, err := resolveModulePaths(filepath.Join("..", ".."))
	testutil.FailErr(t, "resolve module paths", err)
	first, second := t.TempDir(), t.TempDir()
	results, err := generateStructuredCloudPacks(paths.structuredCloudMap, first)
	testutil.FailErr(t, "generate first structured packs", err)
	_, err = generateStructuredCloudPacks(paths.structuredCloudMap, second)
	testutil.FailErr(t, "generate second structured packs", err)
	for _, result := range results {
		rel := filepath.Join("config", "packs", "painted-wolf", "security", "host", "detection-packs", result.PackID)
		firstFiles, listErr := listGeneratedFiles(filepath.Join(first, rel))
		testutil.FailErr(t, "list first generated pack", listErr)
		secondFiles, listErr := listGeneratedFiles(filepath.Join(second, rel))
		testutil.FailErr(t, "list second generated pack", listErr)
		if strings.Join(firstFiles, "\x00") != strings.Join(secondFiles, "\x00") {
			t.Fatalf("%s file sets differ", result.PackID)
		}
		for _, file := range firstFiles {
			left, readErr := readFile(filepath.Join(first, rel, file))
			testutil.FailErr(t, "read first generated file", readErr)
			right, readErr := readFile(filepath.Join(second, rel, file))
			testutil.FailErr(t, "read second generated file", readErr)
			if !bytes.Equal(left, right) {
				t.Fatalf("%s/%s differs", result.PackID, file)
			}
		}
	}
}

func TestStructuredCloudGeneratedRulesPreserveReviewedPolicy(t *testing.T) {
	t.Parallel()
	paths, err := resolveModulePaths(filepath.Join("..", ".."))
	testutil.FailErr(t, "resolve module paths", err)
	tmp := t.TempDir()
	_, err = generateStructuredCloudPacks(paths.structuredCloudMap, tmp)
	testutil.FailErr(t, "generate structured cloud packs", err)

	catalog, err := loadStructuredCloudCatalog(paths.structuredCloudMap)
	testutil.FailErr(t, "load structured cloud catalog", err)
	loaded, err := shippedDetectionCatalog()
	testutil.FailErr(t, "load detection catalog", err)
	for _, provider := range catalog.Providers {
		source, _ := loaded.PackByID(provider.SourcePack)
		for _, sourceRule := range source.Rules {
			path := filepath.Join(tmp, "config", "packs", "painted-wolf", "security", "host", "detection-packs", provider.OutputPack, "rules", sourceRule.Slug+".yml")
			body, readErr := readFile(path)
			testutil.FailErr(t, "read generated rule", readErr)
			generated, parseErr := detectionpack.ParseRule(body)
			testutil.FailErr(t, "parse generated rule", parseErr)
			if !generated.Supported || generated.Level != sourceRule.Level || strings.Join(generated.Tags, "\x00") != strings.Join(sourceRule.Tags, "\x00") {
				t.Fatalf("%s/%s policy drift: source=%+v generated=%+v", provider.ID, sourceRule.Slug, sourceRule, generated)
			}
		}
	}
}

func TestStructuredCloudOperationRequiresOperationBearingKey(t *testing.T) {
	t.Parallel()
	paths, err := resolveModulePaths(filepath.Join("..", ".."))
	testutil.FailErr(t, "resolve module paths", err)
	tmp := t.TempDir()
	_, err = generateStructuredCloudPacks(paths.structuredCloudMap, tmp)
	testutil.FailErr(t, "generate structured cloud packs", err)
	path := filepath.Join(tmp, "config", "packs", "painted-wolf", "security", "host", "detection-packs", "gcp-structured-actions", "rules", "credential-mint.yml")
	body, err := readFile(path)
	testutil.FailErr(t, "read credential rule", err)
	rule, err := detectionpack.ParseRule(body)
	testutil.FailErr(t, "parse credential rule", err)
	base := detectionpack.ActionObservation{Tool: "mcp_gcp_call", EffectReach: detectionpack.EffectReachRemote}
	base.ToolArgs = []string{"action=iam.serviceAccountKeys.create"}
	if !rule.Matches(detectionpack.NewEvent(base)) {
		t.Fatal("canonical action argument did not match")
	}
	base.ToolArgs = []string{"note=iam.serviceAccountKeys.create"}
	if rule.Matches(detectionpack.NewEvent(base)) {
		t.Fatal("unrelated argument value matched structured operation")
	}
}

func TestStructuredCloudFixturesCoverEveryDeclaredVariantGroup(t *testing.T) {
	t.Parallel()
	paths, err := resolveModulePaths(filepath.Join("..", ".."))
	testutil.FailErr(t, "resolve module paths", err)
	catalog, err := loadStructuredCloudCatalog(paths.structuredCloudMap)
	testutil.FailErr(t, "load structured cloud catalog", err)
	tmp := t.TempDir()
	_, err = generateStructuredCloudPacks(paths.structuredCloudMap, tmp)
	testutil.FailErr(t, "generate structured cloud packs", err)

	for _, provider := range catalog.Providers {
		fixturesPath := filepath.Join(tmp, "config", "packs", "painted-wolf", "security", "host", "detection-packs", provider.OutputPack, "fixtures.yaml")
		raw, readErr := readFile(fixturesPath)
		testutil.FailErr(t, "read emitted fixtures "+provider.OutputPack, readErr)
		assertFixturesReconcileVariantGroups(t, provider.ID, provider.Rules, raw)
	}
}

func TestStructuredCloudSyntheticMultiVariantFixtureInventory(t *testing.T) {
	t.Parallel()
	provider := structuredCloudProvider{
		ID:             "synthetic",
		SourcePack:     "synthetic-cli",
		OutputPack:     "synthetic-structured-actions",
		FixtureTool:    "mcp_synth_call",
		FixtureSubject: "synth.call",
		ReadOperation:  "synth.items.get",
		Rules: []structuredCloudRule{
			{
				SourceRule: "multi-variant-control",
				Variants: []structuredCloudVariant{
					{
						Operations:  []string{"synth.alpha.write", "synth.alpha.replace"},
						RequireAll:  []structuredCloudRequirement{{Any: []string{`(?i)^scope=wide$`}}},
						FixtureArgs: map[string]string{"scope": "wide"},
					},
					{
						Operations:  []string{"synth.beta.write"},
						RequireAll:  []structuredCloudRequirement{{Any: []string{`(?i)^mode=open$`}}},
						FixtureArgs: map[string]string{"mode": "open"},
					},
				},
			},
		},
	}
	resolved := []structuredCloudResolvedRule{{
		Source:  detectionpack.Rule{Slug: "multi-variant-control"},
		Mapping: provider.Rules[0],
	}}
	emitted := renderStructuredCloudFixtures(provider, resolved)
	assertFixturesReconcileVariantGroups(t, provider.ID, provider.Rules, []byte(emitted))
}

func assertFixturesReconcileVariantGroups(t *testing.T, providerID string, declaredRules []structuredCloudRule, rawFixtures []byte) {
	t.Helper()
	var doc struct {
		Fixtures []struct {
			Rule     string                      `yaml:"rule"`
			Positive []detectionpack.FixtureCase `yaml:"positive"`
			Negative []detectionpack.FixtureCase `yaml:"negative"`
		} `yaml:"fixtures"`
	}
	testutil.FailErr(t, "parse emitted fixtures YAML for "+providerID, yaml.Unmarshal(rawFixtures, &doc))

	emittedByRule := make(map[string]struct {
		positive []detectionpack.FixtureCase
		negative []detectionpack.FixtureCase
	}, len(doc.Fixtures))
	for _, entry := range doc.Fixtures {
		emittedByRule[entry.Rule] = struct {
			positive []detectionpack.FixtureCase
			negative []detectionpack.FixtureCase
		}{positive: entry.Positive, negative: entry.Negative}
	}

	if len(emittedByRule) != len(declaredRules) {
		t.Fatalf("%s emitted fixture rules=%d want %d", providerID, len(emittedByRule), len(declaredRules))
	}

	for _, rule := range declaredRules {
		emitted, ok := emittedByRule[rule.SourceRule]
		if !ok {
			t.Fatalf("%s missing fixture entry for rule %q", providerID, rule.SourceRule)
		}
		// Map each declared operation to its stable variant-group index independently of emitter order.
		opToGroup := map[string]int{}
		for groupIdx, variant := range rule.Variants {
			for _, op := range variant.Operations {
				opToGroup[op] = groupIdx
			}
		}
		coveredPosGroups := map[int]int{}
		for _, pos := range emitted.positive {
			action, _ := pos.Args["action"].(string)
			groupIdx, known := opToGroup[action]
			if !known {
				t.Fatalf("%s/%s emitted positive action %q not in any declared variant group", providerID, rule.SourceRule, action)
			}
			coveredPosGroups[groupIdx]++
		}
		for groupIdx := range rule.Variants {
			if coveredPosGroups[groupIdx] != 1 {
				t.Fatalf("%s/%s variant group %d positive fixture count=%d want 1", providerID, rule.SourceRule, groupIdx, coveredPosGroups[groupIdx])
			}
		}
		// Verify every variant group with RequireAll has a missing-context negative fixture.
		missingCtxNegGroups := map[int]int{}
		for _, neg := range emitted.negative {
			if len(neg.Args) != 1 {
				continue
			}
			action, _ := neg.Args["action"].(string)
			if groupIdx, known := opToGroup[action]; known {
				missingCtxNegGroups[groupIdx]++
			}
		}
		for groupIdx, variant := range rule.Variants {
			if len(variant.RequireAll) > 0 && missingCtxNegGroups[groupIdx] < 1 {
				t.Fatalf("%s/%s variant group %d requires context but lacks missing-context negative fixture", providerID, rule.SourceRule, groupIdx)
			}
		}
	}
}

func readFile(path string) ([]byte, error) {
	return os.ReadFile(path) // #nosec G304 -- test-generated path
}
