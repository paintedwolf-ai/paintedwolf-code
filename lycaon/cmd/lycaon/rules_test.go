package main

// The rules verb: dispatch, flag parsing, and a passing check run.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
)

func TestRunRulesDispatchFaults(t *testing.T) {
	ctx := context.Background()
	err := runRules(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("runRules(nil) = %v", err)
	}
	err = runRules(ctx, []string{"bogus"})
	if err == nil || !strings.Contains(err.Error(), "unknown rules command") {
		t.Fatalf("runRules(bogus) = %v", err)
	}
	err = runRulesTest(ctx, []string{"--bogus"})
	if err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("runRulesTest(--bogus) = %v", err)
	}
}

func TestRunRulesTestNoRulesFound(t *testing.T) {
	err := runRulesTest(context.Background(), []string{"--project", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "no rules found") {
		t.Fatalf("empty project: %v", err)
	}
}

func TestRunRulesTestChecksRule(t *testing.T) {
	dir := t.TempDir()
	rule := filepath.Join(dir, "rule.yaml")
	body := "spec_version: '1.0'\nid: PROBE_RULE\nkind: policy\non: tool.pre_invoke\n" +
		"selector: {}\neffect: warn\nwhen: 'true'\nwhat: test\n"
	if err := os.WriteFile(rule, []byte(body), 0o644); err != nil {
		t.Fatalf("write rule: %v", err)
	}
	// The rules test verb runs the check pipeline over an explicit path.
	if err := runRulesTest(context.Background(), []string{rule, "--json"}); err != nil {
		t.Fatalf("runRulesTest(%q): %v", rule, err)
	}
	// The full verb dispatch reaches runRules through the CLI switch.
	if err := run(context.Background(), []string{"rules", "test", rule}); err != nil {
		t.Fatalf("run(rules test): %v", err)
	}
	if err := run(context.Background(), []string{"rules", "bogus"}); err == nil ||
		!strings.Contains(err.Error(), "unknown rules command") {
		t.Fatalf("run(rules bogus) = %v", err)
	}
}

func TestRulesUpgradeRewritesCandidateRulesAndNamesTheRest(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "KEEP.yaml")
	redact := filepath.Join(dir, "REDACT.yaml")
	final := filepath.Join(dir, "FINAL.yaml")
	files := map[string]string{
		keep:   "oar: '1.0'\nid: KEEP\nkind: policy\nanchor: tool.rejected\neffect: warn\n",
		redact: "oar: '1.0'\nid: REDACT\nkind: policy\nanchor: tool.post_invoke\neffect: transform\n",
		final:  "spec_version: \"1.0\"\nid: FINAL\nkind: policy\non: tool.rejected\nselector: {}\neffect: warn\n",
	}
	for path, body := range files {
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(body), 0o600))
	}
	var out bytes.Buffer
	err := runRulesUpgrade([]string{keep, redact, final}, &out)
	if err == nil || !strings.Contains(err.Error(), "REDACT.yaml") || !strings.Contains(out.String(), "upgraded "+keep) {
		t.Fatalf("err=%v out=%s", err, &out)
	}
	if got, _ := os.ReadFile(keep); !strings.Contains(string(got), `spec_version: "1.0"`) {
		t.Fatalf("candidate rule not rewritten:\n%s", got)
	}
	for _, path := range []string{redact, final} {
		if got, _ := os.ReadFile(path); string(got) != files[path] {
			t.Fatalf("%s changed:\n%s", path, got)
		}
	}
	if err := runRulesUpgrade(nil, &out); err == nil {
		t.Fatal("upgrade without paths succeeded")
	}
	if err := runRulesUpgrade([]string{filepath.Join(dir, "absent.yaml")}, &out); err == nil {
		t.Fatal("upgrade of a missing file succeeded")
	}
}

func TestRulesUpgradeRefusesMultiDocumentFileWithoutModifyingBytes(t *testing.T) {
	dir := t.TempDir()
	multiPath := filepath.Join(dir, "MULTI.yaml")
	leadingPath := filepath.Join(dir, "LEADING.yaml")
	multiBody := "oar: '1.0'\nid: FIRST\nkind: policy\nanchor: tool.rejected\neffect: warn\n---\noar: '1.0'\nid: SECOND\nkind: policy\nanchor: tool.rejected\neffect: block\n"
	leadingBody := "---\noar: '1.0'\nid: LEADING\nkind: policy\nanchor: tool.rejected\neffect: warn\n"
	testutil.FailErr(t, "write MULTI.yaml", os.WriteFile(multiPath, []byte(multiBody), 0o600))
	testutil.FailErr(t, "write LEADING.yaml", os.WriteFile(leadingPath, []byte(leadingBody), 0o600))

	var out bytes.Buffer
	err := runRulesUpgrade([]string{multiPath, leadingPath}, &out)
	if err == nil || !strings.Contains(err.Error(), "MULTI.yaml") || !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Fatalf("err = %v, want multi-document refusal naming MULTI.yaml", err)
	}
	gotMulti, readErr := os.ReadFile(multiPath)
	testutil.FailErr(t, "read MULTI.yaml", readErr)
	if string(gotMulti) != multiBody {
		t.Fatalf("MULTI.yaml was modified:\ngot:\n%s\nwant:\n%s", gotMulti, multiBody)
	}
	gotLeading, readErr := os.ReadFile(leadingPath)
	testutil.FailErr(t, "read LEADING.yaml", readErr)
	if !strings.Contains(string(gotLeading), `spec_version: "1.0"`) || !strings.Contains(string(gotLeading), "on: tool.rejected") {
		t.Fatalf("LEADING.yaml was not upgraded:\n%s", gotLeading)
	}
}

func TestWriteRulesTestTextRedactsDetailAndPreservesRuleSummaries(t *testing.T) {
	const bearerSecret = "tok_c5_rules_bearer_3322"
	const keySecret = "sk_c5_rules_apikey_2211"

	results := []oar.RuleCheckResult{
		{
			RuleID:    "SAFE_RULE",
			Path:      "policy/safe.yaml",
			Code:      oar.RuleCheckOK,
			Scenarios: 3,
		},
		{
			RuleID: "PACK_FAIL_RULE",
			Path:   "policy/fail.yaml",
			Code:   "scenario_mismatch",
			Detail: "scenario output contained Bearer " + bearerSecret + "\nand api_key=" + keySecret + " in detail",
		},
	}

	var out bytes.Buffer
	writeRulesTestText(&out, results, 1)
	rendered := out.String()

	exposure.Absent(t, rendered, bearerSecret)
	exposure.Absent(t, rendered, keySecret)
	for _, want := range []string{
		"ok   SAFE_RULE",
		"3 scenario(s)",
		"FAIL PACK_FAIL_RULE",
		"scenario_mismatch",
		"Bearer [REDACTED]",
		"api_key=[REDACTED]",
		"rules test: 2 rule(s), 1 failed",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered rules test output missing %q:\n%s", want, rendered)
		}
	}

	var jsonOut bytes.Buffer
	testutil.FailErr(t, "write rules test JSON", writeRulesTestJSON(&jsonOut, results))
	rawJSON := jsonOut.String()
	exposure.Absent(t, rawJSON, bearerSecret)
	exposure.Absent(t, rawJSON, keySecret)

	var rawItems []map[string]any
	testutil.FailErr(t, "unmarshal raw rules test JSON", json.Unmarshal(jsonOut.Bytes(), &rawItems))
	if len(rawItems) != 2 {
		t.Fatalf("expected 2 JSON results, got %d:\n%s", len(rawItems), rawJSON)
	}
	if _, hasDetail := rawItems[0]["detail"]; hasDetail {
		t.Fatalf("passing rule should omit empty detail via omitempty:\n%s", rawJSON)
	}

	var parsed []oar.RuleCheckResult
	testutil.FailErr(t, "unmarshal rules test JSON", json.Unmarshal(jsonOut.Bytes(), &parsed))
	if parsed[0].RuleID != "SAFE_RULE" || parsed[0].Path != "policy/safe.yaml" || parsed[0].Code != oar.RuleCheckOK || parsed[0].Scenarios != 3 {
		t.Fatalf("unexpected passing rule JSON: %+v", parsed[0])
	}
	if parsed[1].RuleID != "PACK_FAIL_RULE" || parsed[1].Path != "policy/fail.yaml" || parsed[1].Code != "scenario_mismatch" || !strings.Contains(parsed[1].Detail, "Bearer [REDACTED]") || !strings.Contains(parsed[1].Detail, "api_key=[REDACTED]") {
		t.Fatalf("unexpected failing rule JSON: %+v", parsed[1])
	}
}
