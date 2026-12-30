package oar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
)

func TestCheckRuleFiles_TutorialPackBaselineAndYAMLOnlyMutation(t *testing.T) {
	setupAuthorCheckRenderer(t)
	packDir := filepath.Join(configlayout.FindModuleRoot(), "config", "fixtures", "tutorial-pack")
	policyDir := filepath.Join(packDir, "policy")

	baseline, err := CheckRuleFiles(context.Background(), []string{policyDir}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(baseline tutorial pack): %v", err)
	}
	if len(baseline) != 1 {
		t.Fatalf("baseline results = %d, want 1: %+v", len(baseline), baseline)
	}
	if !baseline[0].OK() {
		t.Fatalf("baseline tutorial pack failed unexpectedly: %+v", baseline[0])
	}
	if baseline[0].RuleID != "TRIAGE_LITE_WRITE_FORBIDDEN" || baseline[0].Scenarios != 3 {
		t.Fatalf("baseline result = %+v, want TRIAGE_LITE_WRITE_FORBIDDEN with 3 scenarios", baseline[0])
	}

	tmpPack := t.TempDir()
	copyTree(t, packDir, tmpPack)
	rulePath := filepath.Join(tmpPack, "policy", "TRIAGE_LITE_WRITE_FORBIDDEN.yaml")
	raw, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatalf("read copied tutorial rule: %v", err)
	}
	orig := `when: paintedwolf.operation in ["write", "edit"] && paintedwolf.session_posture == "spec"`
	mutated := strings.Replace(string(raw), orig, `when: 'false'`, 1)
	if mutated == string(raw) {
		t.Fatalf("expected %s to contain original when predicate", rulePath)
	}
	if err := os.WriteFile(rulePath, []byte(mutated), 0o600); err != nil {
		t.Fatalf("write mutated tutorial rule: %v", err)
	}

	got, err := CheckRuleFiles(context.Background(), []string{filepath.Join(tmpPack, "policy")}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(mutated tutorial pack): %v", err)
	}
	if len(got) != 1 || got[0].Code != RuleCheckScenarioMismatch {
		t.Fatalf("expected scenario_mismatch after YAML-only mutation, got %+v", got)
	}
	if !strings.Contains(got[0].Detail, "write-blocked") {
		t.Fatalf("mismatch detail = %q, want failing fixture write-blocked", got[0].Detail)
	}
}

func TestBindFixtureToRules_IdentityOrderAndDiagnostics(t *testing.T) {
	ruleA := &Rule{
		ID:        "RULE_A",
		Namespace: "ns.one",
		raw:       map[string]any{"spec_version": "1.0", "id": "RULE_A", "namespace": "ns.one"},
	}
	ruleB := &Rule{
		ID:        "RULE_B",
		Namespace: "ns.one",
		raw:       map[string]any{"spec_version": "1.0", "id": "RULE_B", "namespace": "ns.one"},
	}
	sharedOne := &Rule{
		ID:        "SHARED",
		Namespace: "ns.one",
		raw:       map[string]any{"spec_version": "1.0", "id": "SHARED", "namespace": "ns.one"},
	}
	sharedTwo := &Rule{
		ID:        "SHARED",
		Namespace: "ns.two",
		raw:       map[string]any{"spec_version": "1.0", "id": "SHARED", "namespace": "ns.two"},
	}

	// Declared multi-rule order is preserved using minimal identity-only refs.
	abIdx, err := NewAdmittedRuleIndex([]*Rule{ruleA, ruleB})
	if err != nil {
		t.Fatalf("NewAdmittedRuleIndex(A, B): %v", err)
	}
	multiFx := ConformanceFixture{
		ID:   "multi-order",
		Rule: json.RawMessage(`[{"id":"RULE_B"},{"id":"RULE_A"}]`),
	}
	bound, resolved, err := abIdx.BindFixture(multiFx)
	if err != nil {
		t.Fatalf("BindFixture(multi-order): %v", err)
	}
	if len(resolved) != 2 || resolved[0].ID != "RULE_B" || resolved[1].ID != "RULE_A" {
		t.Fatalf("resolved order = %+v, want [RULE_B RULE_A]", resolved)
	}
	refs, err := FixtureRuleRefs(bound)
	if err != nil {
		t.Fatalf("FixtureRuleRefs(bound): %v", err)
	}
	if len(refs) != 2 || refs[0].ID != "RULE_B" || refs[1].ID != "RULE_A" {
		t.Fatalf("bound rule order = %+v, want [RULE_B RULE_A]", refs)
	}

	// Missing admitted rule fails explicitly.
	aIdx, err := NewAdmittedRuleIndex([]*Rule{ruleA})
	if err != nil {
		t.Fatalf("NewAdmittedRuleIndex(A): %v", err)
	}
	missingFx := ConformanceFixture{ID: "missing", Rule: json.RawMessage(`{"id":"NO_SUCH_RULE"}`)}
	if _, _, err := aIdx.BindFixture(missingFx); err == nil || !strings.Contains(err.Error(), "missing admitted rule") {
		t.Fatalf("expected missing admitted rule error, got %v", err)
	}

	// Duplicate resolved reference (bare + qualified to the same rule) fails.
	dupResolvedFx := ConformanceFixture{
		ID:   "dup-resolved",
		Rule: json.RawMessage(`[{"id":"RULE_A"},{"id":"RULE_A","namespace":"ns.one"}]`),
	}
	if _, _, err := abIdx.BindFixture(dupResolvedFx); err == nil || !strings.Contains(err.Error(), "duplicate resolved rule") {
		t.Fatalf("expected duplicate resolved rule error, got %v", err)
	}

	// Distinct namespaces with the same bare ID preserve declared order.
	sharedIdx, err := NewAdmittedRuleIndex([]*Rule{sharedOne, sharedTwo})
	if err != nil {
		t.Fatalf("NewAdmittedRuleIndex(shared): %v", err)
	}
	bothNSFx := ConformanceFixture{
		ID:   "both-namespaces",
		Rule: json.RawMessage(`[{"id":"SHARED","namespace":"ns.two"},{"id":"SHARED","namespace":"ns.one"}]`),
	}
	if _, gotRules, err := sharedIdx.BindFixture(bothNSFx); err != nil ||
		len(gotRules) != 2 || gotRules[0].Namespace != "ns.two" || gotRules[1].Namespace != "ns.one" {
		t.Fatalf("distinct namespace multi-rule failed: rules=%+v err=%v", gotRules, err)
	}

	// Ambiguous bare ID across namespaces fails, while namespace-qualified ref succeeds.
	ambigFx := ConformanceFixture{ID: "ambig", Rule: json.RawMessage(`{"id":"SHARED"}`)}
	if _, _, err := sharedIdx.BindFixture(ambigFx); err == nil || !strings.Contains(err.Error(), "ambiguous rule identity") {
		t.Fatalf("expected ambiguous rule identity error, got %v", err)
	}
	qualFx := ConformanceFixture{ID: "qualified", Rule: json.RawMessage(`{"id":"SHARED","namespace":"ns.two"}`)}
	if _, gotRules, err := sharedIdx.BindFixture(qualFx); err != nil || len(gotRules) != 1 || gotRules[0].Namespace != "ns.two" {
		t.Fatalf("qualified ref failed: rules=%+v err=%v", gotRules, err)
	}

	// Duplicate admitted rule identity fails explicitly.
	dupAdmitted := &Rule{ID: "RULE_A", Namespace: "ns.one", raw: map[string]any{"id": "RULE_A"}}
	if _, err := NewAdmittedRuleIndex([]*Rule{ruleA, dupAdmitted}); err == nil || !strings.Contains(err.Error(), "duplicate admitted rule identity") {
		t.Fatalf("expected duplicate admitted rule identity error, got %v", err)
	}

	// Orphan fixture (empty rule id) fails explicitly.
	orphanFx := ConformanceFixture{ID: "orphan", Rule: json.RawMessage(`{}`)}
	if _, _, err := aIdx.BindFixture(orphanFx); err == nil || !strings.Contains(err.Error(), "orphan") {
		t.Fatalf("expected orphan fixture error, got %v", err)
	}

	// Duplicate fixture IDs fail explicitly.
	err = ValidateUniqueFixtureIDs([]ConformanceFixture{{ID: "same"}, {ID: "same"}})
	if err == nil || !strings.Contains(err.Error(), "duplicate conformance fixture id") {
		t.Fatalf("expected duplicate conformance fixture id error, got %v", err)
	}
}

func TestCheckRuleFiles_PartialSelectionScopingAndStandaloneCorpus(t *testing.T) {
	ruleB := strings.ReplaceAll(authorCheckRule, "AUTHOR_CHECK_RULE", "SECOND_CHECK_RULE")
	fxB := strings.ReplaceAll(authorCheckFiringFixture, "AUTHOR_CHECK_RULE", "SECOND_CHECK_RULE")
	fxB = strings.Replace(fxB, `"id": "fires"`, `"id": "fires-second"`, 1)
	minimalFxA := `{
  "id": "fires-minimal",
  "rule": { "id": "AUTHOR_CHECK_RULE" },
  "input": { "anchor": "tool.pre_invoke", "facts": { "tool": "write", "paintedwolf.session_posture": "spec" }, "host_facts": { "paintedwolf.session_posture": "string" } },
  "expected": { "decision": "block", "code": "AUTHOR_CHECK_RULE" }
}`

	policyDir := authorCheckPaths(t, authorCheckRule, map[string]string{
		"fires_a.json": minimalFxA,
		"fires_b.json": fxB,
	})
	if err := os.WriteFile(filepath.Join(policyDir, "SECOND_CHECK_RULE.yaml"), []byte(ruleB), 0o600); err != nil {
		t.Fatalf("write SECOND_CHECK_RULE.yaml: %v", err)
	}

	// Selecting only AUTHOR_CHECK_RULE.yaml runs fires_a.json (even with
	// minimal id-only ref) and skips auto-discovered fires_b.json.
	singlePath := filepath.Join(policyDir, "AUTHOR_CHECK_RULE.yaml")
	got, err := CheckRuleFiles(context.Background(), []string{singlePath}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(single rule): %v", err)
	}
	if len(got) != 1 || !got[0].OK() || got[0].RuleID != "AUTHOR_CHECK_RULE" || got[0].Scenarios != 1 {
		t.Fatalf("single rule selection results = %+v, want 1 passing AUTHOR_CHECK_RULE with 1 scenario", got)
	}

	// Explicitly naming fires_b.json alongside AUTHOR_CHECK_RULE.yaml fails
	// with missing admitted rule SECOND_CHECK_RULE.
	explicitB := filepath.Join(filepath.Dir(policyDir), "conformance", "fires_b.json")
	gotExplicit, err := CheckRuleFiles(context.Background(), []string{singlePath, explicitB}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(single rule + explicit sibling fixture): %v", err)
	}
	sawMissing := false
	for _, r := range gotExplicit {
		if r.RuleID == "SECOND_CHECK_RULE" && r.Code == RuleCheckScenarioMismatch && strings.Contains(r.Detail, "missing admitted rule") {
			sawMissing = true
		}
	}
	if !sawMissing {
		t.Fatalf("expected missing admitted rule diagnostic for explicit fires_b.json, got %+v", gotExplicit)
	}

	// Standalone generic fixture (no rule directories) remains intact.
	standaloneDir := t.TempDir()
	standalonePath := filepath.Join(standaloneDir, "standalone.json")
	if err := os.WriteFile(standalonePath, []byte(authorCheckFiringFixture), 0o600); err != nil {
		t.Fatalf("write standalone fixture: %v", err)
	}
	standaloneGot, err := CheckRuleFiles(context.Background(), []string{standalonePath}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(standalone fixture): %v", err)
	}
	if len(standaloneGot) != 1 || !standaloneGot[0].OK() || standaloneGot[0].Scenarios != 1 {
		t.Fatalf("standalone fixture results = %+v, want 1 passing fixture", standaloneGot)
	}
}

func TestCheckRuleFiles_CoalescedMultiFileAndSpanningAutoFixture(t *testing.T) {
	ruleB := strings.ReplaceAll(authorCheckRule, "AUTHOR_CHECK_RULE", "SECOND_CHECK_RULE")
	ruleC := strings.ReplaceAll(authorCheckRule, "AUTHOR_CHECK_RULE", "THIRD_CHECK_RULE")
	fxA := `{
  "id": "fires-a",
  "rule": { "id": "AUTHOR_CHECK_RULE" },
  "input": { "anchor": "tool.pre_invoke", "facts": { "tool": "write", "paintedwolf.session_posture": "spec" }, "host_facts": { "paintedwolf.session_posture": "string" } },
  "expected": { "decision": "block", "code": "AUTHOR_CHECK_RULE" }
}`
	fxB := strings.ReplaceAll(fxA, "AUTHOR_CHECK_RULE", "SECOND_CHECK_RULE")
	fxB = strings.Replace(fxB, "fires-a", "fires-b", 1)
	fxC := strings.ReplaceAll(fxA, "AUTHOR_CHECK_RULE", "THIRD_CHECK_RULE")
	fxC = strings.Replace(fxC, "fires-a", "fires-c", 1)

	policyDir := authorCheckPaths(t, authorCheckRule, map[string]string{
		"fires_a.json": fxA,
		"fires_b.json": fxB,
		"fires_c.json": fxC,
	})
	if err := os.WriteFile(filepath.Join(policyDir, "SECOND_CHECK_RULE.yaml"), []byte(ruleB), 0o600); err != nil {
		t.Fatalf("write SECOND_CHECK_RULE.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(policyDir, "THIRD_CHECK_RULE.yaml"), []byte(ruleC), 0o600); err != nil {
		t.Fatalf("write THIRD_CHECK_RULE.yaml: %v", err)
	}

	// Selecting A.yaml and B.yaml in the same dir coalesces into one directory
	// load, passes both A and B once, and skips C's auto fixture.
	pathA := filepath.Join(policyDir, "AUTHOR_CHECK_RULE.yaml")
	pathB := filepath.Join(policyDir, "SECOND_CHECK_RULE.yaml")
	gotAB, err := CheckRuleFiles(context.Background(), []string{pathA, pathB}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(A, B): %v", err)
	}
	if len(gotAB) != 2 || !gotAB[0].OK() || !gotAB[1].OK() {
		t.Fatalf("coalesced A+B results = %+v, want 2 passing rules", gotAB)
	}

	// Passing both a file and its containing directory lets whole-directory win.
	gotWhole, err := CheckRuleFiles(context.Background(), []string{pathA, policyDir}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(A + dir): %v", err)
	}
	if len(gotWhole) != 3 {
		t.Fatalf("whole-directory coalescing results = %d, want 3: %+v", len(gotWhole), gotWhole)
	}
	for _, r := range gotWhole {
		if !r.OK() {
			t.Fatalf("whole-directory rule %s failed: %+v", r.RuleID, r)
		}
	}

	// Auto-discovered multi-rule fixture spanning selected A and unselected C
	// must fail explicitly rather than silently passing.
	spanningAC := `{
  "id": "spans-a-and-c",
  "rule": [{ "id": "AUTHOR_CHECK_RULE" }, { "id": "THIRD_CHECK_RULE" }],
  "input": { "anchor": "tool.pre_invoke", "facts": { "tool": "write", "paintedwolf.session_posture": "spec" }, "host_facts": { "paintedwolf.session_posture": "string" } },
  "expected": { "decision": "block", "code": "AUTHOR_CHECK_RULE" }
}`
	spanPath := filepath.Join(filepath.Dir(policyDir), "conformance", "spans_ac.json")
	if err := os.WriteFile(spanPath, []byte(spanningAC), 0o600); err != nil {
		t.Fatalf("write spanning fixture: %v", err)
	}
	gotSpan, err := CheckRuleFiles(context.Background(), []string{pathA}, authorCheckOpts(t))
	if err != nil {
		t.Fatalf("CheckRuleFiles(A with spanning fixture): %v", err)
	}
	sawSpanFailure := false
	for _, r := range gotSpan {
		if r.Code == RuleCheckScenarioMismatch && strings.Contains(r.Detail, "THIRD_CHECK_RULE") {
			sawSpanFailure = true
		}
	}
	if !sawSpanFailure {
		t.Fatalf("expected explicit failure for spanning auto fixture [A, C], got %+v", gotSpan)
	}
}
