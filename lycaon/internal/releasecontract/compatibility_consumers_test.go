package releasecontract

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestCheckCompatibilityOnlyConsumersUsesSharedCompiledIndexes(t *testing.T) {
	testutil.FailErr(t, "CheckBundledCompatibilityOnlyConsumers", CheckBundledCompatibilityOnlyConsumers(t.Context()))

	testutil.FailErr(t, "InstallBundled", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "InstallEngineDeclarationBundled", oar.InstallEngineDeclarationBundled(""))
	decl := oar.InstalledEngineDeclaration()
	env, err := decl.Environment()
	testutil.FailErr(t, "Environment", err)

	baseEff, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)
	cleanOARIdx, err := oar.IndexEffectiveConsumers(baseEff, "", decl)
	testutil.FailErr(t, "IndexEffectiveConsumers", err)
	cleanReaderIdx, err := prompts.IndexReaderFactConsumers(baseEff)
	testutil.FailErr(t, "IndexReaderFactConsumers", err)
	testutil.FailErr(t, "clean indexes pass", CheckCompatibilityOnlyConsumers(decl, cleanOARIdx, cleanReaderIdx))

	loader, err := oar.NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)

	compileYAML := func(t *testing.T, name, body, nextStepsYAML string) *oar.RuleSet {
		t.Helper()
		dir := t.TempDir()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(body), 0o600))
		rs, loadErr := loader.LoadDir(extpacks.OnDisk(dir))
		testutil.FailErr(t, "LoadDir "+name, loadErr)
		if nextStepsYAML != "" {
			ns, nsErr := oar.DecodeNextSteps([]byte(nextStepsYAML))
			testutil.FailErr(t, "DecodeNextSteps "+name, nsErr)
			rs.All()[0].NextSteps = ns
		}
		return rs
	}

	const baseRuleYAML = `spec_version: "1.0"
id: COMPAT_NEXT
on: tool.pre_invoke
kind: policy
selector: {}
effect: block
when: 'tool == "read_file"'
what: test
`

	// 1. Compiled OAR rules and hints: docs index and compatibility guard must
	// agree across condition reads, requires_facts without condition read,
	// next_steps (program/probe/args/pick/nested or) without requires_facts,
	// and compiled hints.
	for _, tc := range []struct {
		name      string
		yaml      string
		nextSteps string
		wantKind  oar.FactConsumerKind
		want      string
	}{
		{
			name: "compiled condition read",
			yaml: `spec_version: "1.0"
id: COMPAT_COND
on: tool.pre_invoke
kind: policy
selector: {}
effect: block
requires_facts:
  - paintedwolf.hunk_count
when: 'paintedwolf.hunk_count == "1"'
what: test
`,
			wantKind: oar.ConsumerRuleCondition,
			want:     "paintedwolf.hunk_count",
		},
		{
			name: "compiled requires_facts declaration without condition read",
			yaml: `spec_version: "1.0"
id: COMPAT_REQ_ONLY
on: tool.pre_invoke
kind: policy
selector: {}
effect: block
requires_facts:
  - paintedwolf.pending_count
when: 'tool == "read_file"'
what: test
`,
			wantKind: oar.ConsumerRuleCondition,
			want:     "paintedwolf.pending_count",
		},
		{
			name: "compiled next_steps program",
			yaml: baseRuleYAML,
			nextSteps: `steps:
  - tool: run_command
    program: ["git", "{{ paintedwolf.hunk_count }}"]
    say: "run {{ call }}"
`,
			wantKind: oar.ConsumerRuleNextSteps,
			want:     "paintedwolf.hunk_count",
		},
		{
			name: "compiled next_steps probe",
			yaml: baseRuleYAML,
			nextSteps: `steps:
  - tool: run_command
    program: ["git", "status"]
    probe: ["git", "{{ paintedwolf.pending_count }}"]
    say: "run {{ call }}"
`,
			wantKind: oar.ConsumerRuleNextSteps,
			want:     "paintedwolf.pending_count",
		},
		{
			name: "compiled next_steps args",
			yaml: baseRuleYAML,
			nextSteps: `steps:
  - tool: read_file
    args:
      path: "{{ paintedwolf.tool_loops_used }}"
    say: "read {{ call }}"
`,
			wantKind: oar.ConsumerRuleNextSteps,
			want:     "paintedwolf.tool_loops_used",
		},
		{
			name: "compiled next_steps pick in nested alternative",
			yaml: baseRuleYAML,
			nextSteps: `steps:
  - or:
      - tool: read_file
        pick:
          path: paintedwolf.hunk_count
        say: "read {{ call }}"
`,
			wantKind: oar.ConsumerRuleNextSteps,
			want:     "paintedwolf.hunk_count",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := compileYAML(t, "case", tc.yaml, tc.nextSteps)
			oarIdx, idxErr := oar.IndexRuleSetConsumers(rs, env)
			testutil.FailErr(t, "IndexRuleSetConsumers", idxErr)
			consumers := oarIdx.ConsumersForFact(tc.want)
			if !slices.ContainsFunc(consumers, func(c oar.FactConsumer) bool { return c.Kind == tc.wantKind }) {
				t.Fatalf("docs index consumers(%s) = %v, want kind %s", tc.want, consumers, tc.wantKind)
			}
			err := CheckCompatibilityOnlyConsumers(decl, oarIdx, cleanReaderIdx)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("guard = %v, want error naming %s (must agree with docs index)", err, tc.want)
			}
		})
	}
}

func TestCheckCompatibilityOnlyConsumersReaderAndDeclarations(t *testing.T) {
	testutil.FailErr(t, "InstallBundled", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "InstallEngineDeclarationBundled", oar.InstallEngineDeclarationBundled(""))
	decl := oar.InstalledEngineDeclaration()

	baseEff, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)
	cleanOARIdx, err := oar.IndexEffectiveConsumers(baseEff, "", decl)
	testutil.FailErr(t, "IndexEffectiveConsumers", err)
	cleanReaderIdx, err := prompts.IndexReaderFactConsumers(baseEff)
	testutil.FailErr(t, "IndexReaderFactConsumers", err)

	// Compiled hint proof: OAR's own compiler rejects any dynamic fact binding in
	// a hint ([OAR-HINT-3]).
	loader, err := oar.NewLoader("")
	testutil.FailErr(t, "NewLoader", err)
	loader.SetDeclaration(decl)
	hintDir := t.TempDir()
	hintYAML := "spec_version: \"1.0\"\nid: COMPAT_HINT\nkind: hint\nmessage: ok\nwhat: \"pending {{ paintedwolf.pending_count }}\"\n"
	testutil.FailErr(t, "write hint", os.WriteFile(filepath.Join(hintDir, "COMPAT_HINT.yaml"), []byte(hintYAML), 0o600))
	if _, err := loader.LoadDir(extpacks.OnDisk(hintDir)); err == nil || !strings.Contains(err.Error(), "OAR-HINT-3") {
		t.Fatalf("compiled hint with binding = %v, want OAR-HINT-3 rejection", err)
	}

	// Compiled observation-function proof: build a real declaration with a
	// compatibility_only observation function, compile a rule calling it, and
	// verify both IndexRuleSetConsumers and CheckCompatibilityOnlyConsumers catch it.
	fnDecl := *decl
	fnDecl.HostFacts = append(append([]oar.HostFactDecl(nil), decl.HostFacts...), oar.HostFactDecl{
		Name:              "paintedwolf.compat_fn",
		Type:              "(string) -> string",
		Diagnostic:        true,
		CompatibilityOnly: true,
	})
	fnEnv, err := fnDecl.Environment()
	testutil.FailErr(t, "fnDecl.Environment", err)
	fnLoader, err := oar.NewLoader("")
	testutil.FailErr(t, "fn NewLoader", err)
	fnLoader.SetDeclaration(&fnDecl)
	fnDir := t.TempDir()
	fnYAML := "spec_version: \"1.0\"\nid: COMPAT_FN\non: tool.pre_invoke\nkind: policy\nselector: {}\neffect: block\nrequires_facts:\n  - paintedwolf.compat_fn\nwhen: 'paintedwolf.compat_fn(\"x\") == \"y\"'\nwhat: test\n"
	testutil.FailErr(t, "write fn rule", os.WriteFile(filepath.Join(fnDir, "COMPAT_FN.yaml"), []byte(fnYAML), 0o600))
	fnRS, err := fnLoader.LoadDir(extpacks.OnDisk(fnDir))
	testutil.FailErr(t, "fn LoadDir", err)
	fnIdx, err := oar.IndexRuleSetConsumers(fnRS, fnEnv)
	testutil.FailErr(t, "fn IndexRuleSetConsumers", err)
	if len(fnIdx.ConsumersForFunction("paintedwolf.compat_fn")) == 0 {
		t.Fatal("IndexRuleSetConsumers missed compiled observation function paintedwolf.compat_fn")
	}
	if err := CheckCompatibilityOnlyConsumers(&fnDecl, fnIdx, cleanReaderIdx); err == nil || !strings.Contains(err.Error(), "paintedwolf.compat_fn") {
		t.Fatalf("compiled observation function consumer = %v, want error naming paintedwolf.compat_fn", err)
	}

	// Reader template boundaries:
	// - qualified paintedwolf.<fact> in template expression FAILS (via Raw)
	// - declared Reader alias (e.g. has_git if paintedwolf.has_git were compat) FAILS
	// - unrelated same-spelled undeclared variable (e.g. {{ hunk_count }}) PASSES
	// - plain prose mentioning paintedwolf.hunk_count PASSES
	cloneWithPrompt := func(content string) prompts.ReaderFactConsumerIndex {
		t.Helper()
		cloned := *baseEff
		cloned.Loaded = make(map[string]extpacks.UnitEffective, len(baseEff.Loaded)+1)
		for k, v := range baseEff.Loaded {
			cloned.Loaded[k] = v
		}
		extpackstest.AddMarkdown(&cloned, "painted-wolf/platform", "agents/prompts/test_compat_probe.md", content)
		idx, idxErr := prompts.IndexReaderFactConsumers(&cloned)
		testutil.FailErr(t, "IndexReaderFactConsumers clone", idxErr)
		return idx
	}

	if err := CheckCompatibilityOnlyConsumers(decl, cleanOARIdx, cloneWithPrompt("prose mentioning paintedwolf.hunk_count only\n")); err != nil {
		t.Fatalf("plain prose falsely flagged: %v", err)
	}
	if err := CheckCompatibilityOnlyConsumers(decl, cleanOARIdx, cloneWithPrompt("unrelated same-spelled var: {{ hunk_count }}\n")); err != nil {
		t.Fatalf("unrelated same-spelled non-Reader variable falsely flagged: %v", err)
	}
	if err := CheckCompatibilityOnlyConsumers(decl, cleanOARIdx, cloneWithPrompt("{% if paintedwolf.hunk_count %}yes{% endif %}\n")); err == nil || !strings.Contains(err.Error(), "paintedwolf.hunk_count") {
		t.Fatalf("qualified Reader template consumer = %v, want error naming paintedwolf.hunk_count", err)
	}
	aliasDecl := &oar.EngineDeclaration{
		HostFacts: []oar.HostFactDecl{
			{Name: "paintedwolf.has_git", Type: "bool", Diagnostic: true, CompatibilityOnly: true},
		},
	}
	if err := CheckCompatibilityOnlyConsumers(aliasDecl, cleanOARIdx, cleanReaderIdx); err == nil || !strings.Contains(err.Error(), "declared Reader alias has_git") {
		t.Fatalf("declared Reader alias consumer = %v, want error naming declared Reader alias has_git", err)
	}

	// 3. Nil and non-diagnostic declarations rejected.
	if err := CheckCompatibilityOnlyConsumers(nil, cleanOARIdx, cleanReaderIdx); err == nil {
		t.Fatal("expected error for nil declaration")
	}
	badDecl := &oar.EngineDeclaration{
		HostFacts: []oar.HostFactDecl{{Name: "paintedwolf.hunk_count", Type: "string", CompatibilityOnly: true}},
	}
	if err := CheckCompatibilityOnlyConsumers(badDecl, cleanOARIdx, cleanReaderIdx); err == nil || !strings.Contains(err.Error(), "diagnostic-only") {
		t.Fatalf("non-diagnostic compat decl = %v, want diagnostic-only error", err)
	}
}
