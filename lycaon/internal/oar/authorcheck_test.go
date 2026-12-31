package oar

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
)

// authorCheckPaths writes a rule (and optionally fixtures) into a temp pack and
// returns the policy dir, so each case exercises the same discovery an author's
// pack layout gets.
func authorCheckPaths(t *testing.T, rule string, fixtures map[string]string) string {
	t.Helper()
	root := t.TempDir()
	policy := filepath.Join(root, "policy")
	if err := os.MkdirAll(policy, 0o750); err != nil {
		t.Fatalf("mkdir policy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(policy, "AUTHOR_CHECK_RULE.yaml"), []byte(rule), 0o600); err != nil {
		t.Fatalf("write rule: %v", err)
	}
	if len(fixtures) > 0 {
		dir := filepath.Join(root, "conformance")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir conformance: %v", err)
		}
		for name, body := range fixtures {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatalf("write fixture %s: %v", name, err)
			}
		}
	}
	return policy
}

const authorCheckRule = `spec_version: "1.0"
id: AUTHOR_CHECK_RULE
kind: policy
on: tool.pre_invoke
title: Author check rule
selector:
  tools: [write]
requires_facts: [paintedwolf.session_posture]
when: paintedwolf.session_posture == "spec"
effect: block
x-paintedwolf-emit: rule:author_check
message: Writes are blocked in spec.
what: A write tool was called.
cause: The session is in the spec posture.
why: Spec posture does not change files.
fix: Leave spec before writing.
instead: Branch on Code AUTHOR_CHECK_RULE
`

const authorCheckFiringFixture = `{
  "id": "fires",
  "rule": {
    "spec_version": "1.0",
    "id": "AUTHOR_CHECK_RULE",
    "kind": "policy",
    "on": "tool.pre_invoke",
    "selector": { "tools": ["write"] },
    "requires_facts": ["paintedwolf.session_posture"],
    "when": "paintedwolf.session_posture == \"spec\"",
    "effect": "block",
    "x-paintedwolf-emit": "rule:author_check"
  },
  "input": { "anchor": "tool.pre_invoke", "facts": { "tool": "write", "paintedwolf.session_posture": "spec" }, "host_facts": { "paintedwolf.session_posture": "string" } },
  "expected": { "decision": "block", "code": "AUTHOR_CHECK_RULE" }
}`

func authorCheckOpts(t *testing.T) RuleCheckOptions {
	t.Helper()
	return RuleCheckOptions{
		SchemaDir:         filepath.Join("..", "..", "..", "schemas"),
		AnchorCatalogPath: filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml"),
	}
}

func TestCheckRuleFiles_PassingRuleWithFixtures(t *testing.T) {
	policy := authorCheckPaths(t, authorCheckRule, map[string]string{"fires.json": authorCheckFiringFixture})
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("results = %d want 1: %+v", len(got), got)
	}
	if !got[0].OK() {
		t.Fatalf("expected pass, got %+v", got[0])
	}
	if got[0].Scenarios != 1 {
		t.Fatalf("scenarios = %d want 1", got[0].Scenarios)
	}
}

func TestCheckRuleFiles_ScenarioMismatch(t *testing.T) {
	wrong := strings.Replace(authorCheckFiringFixture, `"decision": "block"`, `"decision": "allow"`, 1)
	policy := authorCheckPaths(t, authorCheckRule, map[string]string{"fires.json": wrong})
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 || got[0].Code != RuleCheckScenarioMismatch {
		t.Fatalf("expected scenario_mismatch, got %+v", got)
	}
}

func TestCheckRuleFiles_UnknownFactIsLoadError(t *testing.T) {
	bad := strings.Replace(authorCheckRule, `when: paintedwolf.session_posture == "spec"`, "when: no_such_fact", 1)
	policy := authorCheckPaths(t, bad, nil)
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 || got[0].Code != RuleCheckLoadError {
		t.Fatalf("expected one load_error, got %+v", got)
	}
	if !strings.Contains(got[0].Detail, "no_such_fact") {
		t.Fatalf("detail does not name the bad fact: %q", got[0].Detail)
	}
}

func TestCheckRuleFiles_LoadError(t *testing.T) {
	bad := strings.Replace(authorCheckRule, "kind: policy", "kind: nonsense", 1)
	policy := authorCheckPaths(t, bad, nil)
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 || got[0].Code != RuleCheckLoadError {
		t.Fatalf("expected load_error, got %+v", got)
	}
}

// A named file is checked by itself: a neighbour that does not load, one that
// does not link, and the fixtures of both are reported only for the directory.
// A neighbour still supplies a rule that the named one refers to.
func TestCheckRuleFiles_NamedFileIsCheckedWithoutItsNeighboursFaults(t *testing.T) {
	const when = `when: paintedwolf.session_posture == "spec"`
	neighbourFixture := strings.ReplaceAll(strings.Replace(authorCheckFiringFixture, `"fires"`, `"neighbour"`, 1), "AUTHOR_CHECK_RULE", "BROKEN_RULE")
	policy := authorCheckPaths(t, authorCheckRule, map[string]string{
		"fires.json":     authorCheckFiringFixture,
		"neighbour.json": neighbourFixture,
	})
	write := func(id, newWhen string) {
		t.Helper()
		body := strings.Replace(strings.ReplaceAll(authorCheckRule, "AUTHOR_CHECK_RULE", id), when, newWhen, 1)
		if err := os.WriteFile(filepath.Join(policy, id+".yaml"), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
	}
	check := func(path string) []RuleCheckResult {
		t.Helper()
		got, err := CheckRuleFiles(context.Background(), []string{path}, authorCheckOpts(t))
		if err != nil {
			t.Fatalf("CheckRuleFiles(%s): %v", path, err)
		}
		return got
	}
	file := filepath.Join(policy, "AUTHOR_CHECK_RULE.yaml")
	write("REFERRING_RULE", when+"\non_error: AUTHOR_CHECK_RULE")

	// The fixture names a rule that no file holds, and nothing explains why.
	got := check(file)
	if len(got) != 2 || got[0].RuleID != "AUTHOR_CHECK_RULE" || !got[0].OK() || got[1].RuleID != "BROKEN_RULE" || got[1].OK() {
		t.Fatalf("beside sound neighbours: got %+v, want the rule to pass and the stray fixture to fail", got)
	}

	write("UNLINKED_RULE", when+"\non_error: NO_SUCH_RULE")
	write("BROKEN_RULE", "when: no_such_fact")
	got = check(file)
	if len(got) != 1 || got[0].RuleID != "AUTHOR_CHECK_RULE" || !got[0].OK() || got[0].Scenarios != 1 {
		t.Fatalf("beside broken neighbours: got %+v, want only the named rule, passing its one fixture", got)
	}
	got = check(filepath.Join(policy, "REFERRING_RULE.yaml"))
	if len(got) != 1 || got[0].RuleID != "REFERRING_RULE" || !got[0].OK() {
		t.Fatalf("a rule that refers to a neighbour: got %+v, want it to pass", got)
	}
	if !slices.ContainsFunc(check(policy), func(r RuleCheckResult) bool {
		return r.RuleID == "BROKEN_RULE" && strings.Contains(r.Detail, "no_such_fact")
	}) {
		t.Fatal("checking the directory did not report its broken rule")
	}
}

func TestCheckRuleFiles_NamedFileWithDifferentRuleIDIsChecked(t *testing.T) {
	root := t.TempDir()
	policy := filepath.Join(root, "policy")
	if err := os.MkdirAll(policy, 0o750); err != nil {
		t.Fatalf("mkdir policy: %v", err)
	}
	otherFile := filepath.Join(policy, "OTHER.yaml")
	if err := os.WriteFile(otherFile, []byte(authorCheckRule), 0o600); err != nil {
		t.Fatalf("write OTHER.yaml: %v", err)
	}
	confDir := filepath.Join(root, "conformance")
	if err := os.MkdirAll(confDir, 0o750); err != nil {
		t.Fatalf("mkdir conformance: %v", err)
	}
	wrongFx := strings.Replace(authorCheckFiringFixture, `"decision": "block"`, `"decision": "allow"`, 1)
	if err := os.WriteFile(filepath.Join(confDir, "fires.json"), []byte(wrongFx), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	got, err := CheckRuleFiles(context.Background(), []string{otherFile}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 || got[0].RuleID != "AUTHOR_CHECK_RULE" || got[0].Code != RuleCheckScenarioMismatch {
		t.Fatalf("named file OTHER.yaml with id AUTHOR_CHECK_RULE = %+v, want 1 scenario_mismatch for AUTHOR_CHECK_RULE", got)
	}
}

func TestCheckRuleFiles_DeduplicatesUncleanFixturePaths(t *testing.T) {
	policy := authorCheckPaths(t, authorCheckRule, map[string]string{"fires.json": authorCheckFiringFixture})
	confDir := filepath.Join(filepath.Dir(policy), "conformance")
	unclean := confDir + string(filepath.Separator) + "." + string(filepath.Separator) + "fires.json"
	got, err := CheckRuleFiles(context.Background(), []string{policy, unclean}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles with unclean duplicate fixture path failed: %v", err)
	}
	if len(got) != 1 || !got[0].OK() || got[0].Scenarios != 1 {
		t.Fatalf("got = %+v, want 1 OK result with 1 scenario", got)
	}
}

func TestCheckRuleFiles_MultipleNamedFilesCheckExactNamesAndScenarioCounts(t *testing.T) {
	setupAuthorCheckRenderer(t)
	root := t.TempDir()
	policy := filepath.Join(root, "policy")
	if err := os.MkdirAll(policy, 0o750); err != nil {
		t.Fatalf("mkdir policy: %v", err)
	}
	ruleA := filepath.Join(policy, "file_a.yaml")
	if err := os.WriteFile(ruleA, []byte(authorCheckRuleWithScenarios), 0o600); err != nil {
		t.Fatalf("write file_a.yaml: %v", err)
	}
	secondBody := strings.ReplaceAll(authorCheckRuleWithScenarios, "AUTHOR_CHECK_RULE", "SECOND_RULE") + `  - id: second
    vars:
      tool: write
      profile: coordinator
    expect_contains:
      - "Leave spec before writing."
`
	ruleB := filepath.Join(policy, "file_b.yaml")
	if err := os.WriteFile(ruleB, []byte(secondBody), 0o600); err != nil {
		t.Fatalf("write file_b.yaml: %v", err)
	}
	got, err := CheckRuleFiles(context.Background(), []string{ruleA, ruleB}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("results = %d, want 2: %+v", len(got), got)
	}
	byID := map[string]RuleCheckResult{}
	for _, r := range got {
		byID[r.RuleID] = r
	}
	if r, ok := byID["AUTHOR_CHECK_RULE"]; !ok || !r.OK() || r.Scenarios != 1 {
		t.Fatalf("AUTHOR_CHECK_RULE result = %+v (ok=%v), want OK with 1 scenario", r, ok)
	}
	if r, ok := byID["SECOND_RULE"]; !ok || !r.OK() || r.Scenarios != 2 {
		t.Fatalf("SECOND_RULE result = %+v (ok=%v), want OK with 2 scenarios", r, ok)
	}
}

// TestCheckRuleFiles_ReadOnly proves the verb writes nothing: an author runs it
// against a pack they are still editing.
func TestCheckRuleFiles_ReadOnly(t *testing.T) {
	policy := authorCheckPaths(t, authorCheckRule, map[string]string{"fires.json": authorCheckFiringFixture})
	root := filepath.Dir(policy)
	before := snapshotTree(t, root)
	if _, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t)); err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	after := snapshotTree(t, root)
	if len(before) != len(after) {
		t.Fatalf("tree changed: %v -> %v", before, after)
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("tree changed at %d: %q -> %q", i, before[i], after[i])
		}
	}
}

func snapshotTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return out
}

// Inline scenarios are part of the rule's copy contract.
const authorCheckRuleWithScenarios = authorCheckRule + `x-paintedwolf-scenarios:
  - id: default
    vars:
      tool: write
      profile: implementer
    expect_contains:
      - "Leave spec before writing."
`

func TestCheckRuleFiles_RunsScenariosDeclaredOnTheRule(t *testing.T) {
	setupAuthorCheckRenderer(t)
	policy := authorCheckPaths(t, authorCheckRuleWithScenarios, nil)
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("results = %d want 1: %+v", len(got), got)
	}
	if got[0].Scenarios != 1 {
		t.Fatalf("scenarios = %d, want the one the rule declares: %+v", got[0].Scenarios, got[0])
	}
	if !got[0].OK() {
		t.Fatalf("expected pass, got %+v", got[0])
	}
}

func TestCheckRuleFiles_DeclaredScenarioMismatchFails(t *testing.T) {
	setupAuthorCheckRenderer(t)
	rule := strings.Replace(authorCheckRuleWithScenarios,
		`      - "Leave spec before writing."`, `      - "words the copy never says"`, 1)
	policy := authorCheckPaths(t, rule, nil)
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 || got[0].Code != RuleCheckScenarioMismatch {
		t.Fatalf("want a scenario mismatch, got %+v", got)
	}
	if !strings.Contains(got[0].Detail, "words the copy never says") {
		t.Fatalf("detail should name what was missing: %+v", got[0])
	}
}

// setupAuthorCheckRenderer installs the guidance renderer the host and the CLI
// verb both wire before rendering a rule's copy.
func setupAuthorCheckRenderer(t *testing.T) {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(
		prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })
}

func TestCheckRuleFiles_ValueOutsideTheFactVocabularyIsConditionInvalid(t *testing.T) {
	bad := strings.NewReplacer(
		"requires_facts: [paintedwolf.session_posture]", "requires_facts: [paintedwolf.scope_mode]",
		`when: paintedwolf.session_posture == "spec"`, `when: paintedwolf.scope_mode == "wirte"`,
	).Replace(authorCheckRule)
	policy := authorCheckPaths(t, bad, nil)
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) != 1 || got[0].Code != RuleCheckConditionInvalid || !strings.Contains(got[0].Detail, "wirte") {
		t.Fatalf("a condition that can never match passed the author check: %+v", got)
	}
}

func TestCheckRuleFiles_EffectiveCatalogSharesValidationAndKeepsBareTrustStrict(t *testing.T) {
	setupAuthorCheckRenderer(t)
	stock, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	if err != nil {
		t.Fatalf("ResolveStockCatalog: %v", err)
	}

	opts := authorCheckOpts(t)
	opts.EffectiveCatalog = stock

	// 1. Resolved bundled stock catalog validates cleanly, including COMMAND_SETTLED_PROCESSES.
	results, err := CheckRuleFiles(context.Background(), nil, opts)
	if err != nil {
		t.Fatalf("CheckRuleFiles(EffectiveCatalog): %v", err)
	}
	found := false
	for _, res := range results {
		if !res.OK() {
			t.Errorf("stock rule %s (%s) failed: %s (%s)", res.RuleID, res.Path, res.Code, res.Detail)
		}
		if res.RuleID == "COMMAND_SETTLED_PROCESSES" {
			found = true
		}
	}
	if !found {
		t.Fatal("CheckRuleFiles(EffectiveCatalog) did not include COMMAND_SETTLED_PROCESSES from bundled stock catalog")
	}

	// 2. Conformance fixture passed alongside EffectiveCatalog executes through the shared path.
	fxDir := t.TempDir()
	fxPath := filepath.Join(fxDir, "fail.json")
	wrongFx := strings.Replace(authorCheckFiringFixture, `"decision": "block"`, `"decision": "allow"`, 1)
	if err := os.WriteFile(fxPath, []byte(wrongFx), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	fxResults, err := CheckRuleFiles(context.Background(), []string{fxPath}, opts)
	if err != nil {
		t.Fatalf("CheckRuleFiles(EffectiveCatalog + fixture): %v", err)
	}
	sawFxMismatch := false
	for _, res := range fxResults {
		if res.Code == RuleCheckScenarioMismatch {
			sawFxMismatch = true
			break
		}
	}
	if !sawFxMismatch {
		t.Fatalf("CheckRuleFiles(EffectiveCatalog + failing fixture) did not report %s", RuleCheckScenarioMismatch)
	}

	// 3. Failing control: invalid declared scenario on a rule in EffectiveCatalog fails with RuleCheckScenarioMismatch.
	badScenarioBody := []byte(authorCheckRule + `x-paintedwolf-scenarios:
  - id: impossible_expectation
    vars:
      tool: edit
      profile: implement
      session_posture: spec
    expect_contains:
      - "words the copy never says"
`)
	units := make(map[string]extpacks.UnitEffective, len(stock.Units)+1)
	maps.Copy(units, stock.Units)
	loaded := make(map[string]extpacks.UnitEffective, len(stock.Loaded)+1)
	maps.Copy(loaded, stock.Loaded)
	unitID := extpacks.PolicyUnitID("AUTHOR_CHECK_RULE")
	badUnit := extpacks.UnitEffective{
		ID:           unitID,
		Kind:         "policy",
		Status:       extpacks.UnitStatusLoaded,
		WinnerPackID: "acme/scenario-control",
		Content:      badScenarioBody,
		Contributions: []extpacks.UnitContribution{{
			PackID:  "acme/scenario-control",
			Path:    extpacks.OnDisk("/tmp/acme/policy/AUTHOR_CHECK_RULE.yaml"),
			Content: badScenarioBody,
		}},
	}
	units[unitID] = badUnit
	loaded[unitID] = badUnit
	badCatalog := &extpacks.EffectiveCatalog{
		Units:  units,
		Loaded: loaded,
		Packs:  slices.Clone(stock.Packs),
	}
	badOpts := authorCheckOpts(t)
	badOpts.EffectiveCatalog = badCatalog
	badResults, err := CheckRuleFiles(context.Background(), nil, badOpts)
	if err != nil {
		t.Fatalf("CheckRuleFiles(bad scenario catalog): %v", err)
	}
	sawScenarioMismatch := false
	for _, res := range badResults {
		if res.RuleID == "AUTHOR_CHECK_RULE" && res.Code == RuleCheckScenarioMismatch {
			sawScenarioMismatch = true
			break
		}
	}
	if !sawScenarioMismatch {
		t.Fatalf("CheckRuleFiles(EffectiveCatalog) missed invalid declared scenario on AUTHOR_CHECK_RULE")
	}

	// 4. Bare on-disk CheckRuleFiles must still reject host family declarations.
	onDiskWithFamily := authorCheckRule + "x-paintedwolf-families: [sandbox_post_invoke]\n"
	policy := authorCheckPaths(t, onDiskWithFamily, nil)
	got, err := CheckRuleFiles(context.Background(), []string{policy}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	if len(got) == 0 || got[0].OK() {
		t.Fatalf("bare on-disk CheckRuleFiles accepted host family declaration: %+v", got)
	}
}

func TestCheckRuleFilesReportsNamedFileWithoutRule(t *testing.T) {
	dir := t.TempDir()
	hintOnly := filepath.Join(dir, "HINT_ONLY.yaml")
	const hintDoc = `spec_version: "1.0"
id: HINT_ONLY
kind: hint
on: tool.pre_invoke
selector: {}
what: "hint only, produces no rule"
`
	if err := os.WriteFile(hintOnly, []byte(hintDoc), 0o600); err != nil {
		t.Fatalf("write hint file: %v", err)
	}
	results, err := CheckRuleFiles(context.Background(), []string{hintOnly}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles: %v", err)
	}
	found := false
	for _, res := range results {
		if res.Code == RuleCheckLoadError && res.Path == normalizeCheckPath(hintOnly) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected RuleCheckLoadError for named file %s without a rule, got %+v", hintOnly, results)
	}

	// Relative and absolute paths to the same file must normalize identically.
	opts := authorCheckOpts(t)
	for _, path := range []*string{&opts.SchemaDir, &opts.AnchorCatalogPath} {
		abs, err := filepath.Abs(*path)
		if err != nil {
			t.Fatalf("absolute %s: %v", *path, err)
		}
		*path = abs
	}
	t.Chdir(dir)
	if gotRel, gotAbs := normalizeCheckPath("HINT_ONLY.yaml"), normalizeCheckPath(hintOnly); gotRel != gotAbs {
		t.Fatalf("normalizeCheckPath relative %q != absolute %q", gotRel, gotAbs)
	}
	relResults, err := CheckRuleFiles(context.Background(), []string{"HINT_ONLY.yaml"}, opts)
	if err != nil {
		t.Fatalf("CheckRuleFiles(relative): %v", err)
	}
	relFound := false
	for _, res := range relResults {
		if res.Code == RuleCheckLoadError && res.Path == normalizeCheckPath(hintOnly) {
			relFound = true
			break
		}
	}
	if !relFound {
		t.Fatalf("relative CheckRuleFiles did not normalize to %s: %+v", normalizeCheckPath(hintOnly), relResults)
	}
}
