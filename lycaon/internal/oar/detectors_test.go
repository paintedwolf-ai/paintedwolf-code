package oar

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSecretMatchDetectorRegistered(t *testing.T) {
	reg := NewDetectorRegistry()
	reg.Register(SecretMatchDetector{Matcher: &secretmatch.Matcher{}})
	gc := NewGuardContext()
	gc.Content.Content = "no secrets here"
	findings, err := reg.Dispatch("detector://secretmatch", gc)
	testutil.FailErr(t, "dispatch secretmatch", err)
	if len(findings) != 1 || findings[0].Fact != "secret_matches" {
		t.Fatalf("got %#v", findings)
	}
}

func TestDetectorApplyFindingsAndWhen(t *testing.T) {
	l, err := NewLoader("")
	testutil.FailErr(t, "loader", err)
	rule := &Rule{
		SpecVersion: SupportedSpecVersion,
		ID:          "DETECTOR_ECHO_THRESHOLD",
		Kind:        KindDetector,
		Anchor:      AnchorToolPreInvoke,
		Effect:      oarcore.EffectBlock,
		Emit:        "guard:detector",
		When:        "prompt_injection_score > 0.8",
		Detector:    &DetectorRef{Ref: "detector://echo"},
		OnError:     "fail_closed",
	}
	reg := NewDetectorRegistry()
	reg.Register(EchoDetector{Score: 0.91})
	rule = loadDetectorTestRule(t, l, reg, rule, "prompt_injection_score")
	p := NewGuardPipeline(NewRuleSet([]*Rule{rule}), l, NewCounterStore())
	p.SetDetectors(reg)

	res, err := p.Evaluate(context.Background(), StagePreInvoke, NewGuardContext())
	testutil.FailErr(t, "evaluate", err)
	if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		t.Fatalf("expected block, got %#v", res.Decision)
	}

	reg2 := NewDetectorRegistry()
	reg2.Register(EchoDetector{Score: 0})
	p.SetDetectors(reg2)
	res, err = p.Evaluate(context.Background(), StagePreInvoke, NewGuardContext())
	testutil.FailErr(t, "evaluate zero score", err)
	if res.Decision != nil {
		t.Fatalf("score 0 should not fire threshold, got %#v", res.Decision)
	}
}

func TestDetectorOnErrorFailClosed(t *testing.T) {
	l, err := NewLoader("")
	testutil.FailErr(t, "loader", err)
	rule := &Rule{
		SpecVersion: SupportedSpecVersion,
		ID:          "DETECTOR_FAIL",
		Kind:        KindDetector,
		Anchor:      AnchorToolPreInvoke,
		Effect:      oarcore.EffectBlock,
		Emit:        "guard:detector",
		When:        "prompt_injection_score > 0.8",
		Detector:    &DetectorRef{Ref: "detector://always-fail"},
		OnError:     "fail_closed",
	}
	reg := NewDetectorRegistry()
	reg.Register(ErrDetectorAlwaysFail{})
	rule = loadDetectorTestRule(t, l, reg, rule, "prompt_injection_score")
	p := NewGuardPipeline(NewRuleSet([]*Rule{rule}), l, NewCounterStore())
	p.SetDetectors(reg)
	res, err := p.Evaluate(context.Background(), StagePreInvoke, NewGuardContext())
	testutil.FailErr(t, "evaluate", err)
	if res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		t.Fatalf("fail_closed should treat detector error as block, got %#v", res.Decision)
	}
}

// [OAR-DOC-22] Provenance never permits replacing the same qualified rule.
func TestMergeTieredRejectsEveryDuplicateIdentity(t *testing.T) {
	for _, tier := range []Tier{TierBuiltin, TierPack} {
		first := NewRuleSet([]*Rule{{ID: "R1", Kind: KindPolicy, Anchor: "a", Effect: oarcore.EffectBlock, Tier: TierBuiltin, Source: "builtin", Mandatory: true}})
		second := NewRuleSet([]*Rule{{ID: "R1", Kind: KindPolicy, Anchor: "a", Effect: oarcore.EffectWarn, Tier: tier, Source: "extension"}})
		if _, err := MergeTiered(first, second); err == nil {
			t.Fatalf("duplicate identity accepted from %s", tier)
		}
	}
}

func TestDoc9LoadTiersRejectsPackReplacingBuiltin(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader("")
	testutil.FailErr(t, "loader", err)

	writeHint := func(dir, code, effect string) {
		t.Helper()
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o700))
		body := "spec_version: '1.0'\nid: " + code + "\nkind: policy\non: tool.pre_invoke\nselector: {}\neffect: " + effect + "\nwhen: 'true'\nwhat: test\n"

		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, code+".yaml"), []byte(body), 0o600))
	}

	builtin := t.TempDir()
	pack := t.TempDir()
	writeHint(builtin, "DEMO_RULE", "block")
	writeHint(pack, "DEMO_RULE", "warn")

	_, err = l.LoadTiers(TierLoad{BuiltinDir: extpacks.OnDisk(builtin), Packs: []PackSource{{Name: "fixture", Dir: pack}}})
	if err == nil || !strings.Contains(err.Error(), "[OAR-DOC-22]") {
		t.Fatalf("load duplicate identity: %v", err)
	}
}

// EchoDetector returns a fixed score for conformance fixtures (echo of fixture input).
type EchoDetector struct {
	Score float64
	Fact  string // default prompt_injection_score
}

func (EchoDetector) Name() string { return "echo" }

func (e EchoDetector) Inspect(_ *GuardContext) ([]Finding, error) {
	fact := e.Fact
	if fact == "" {
		fact = "prompt_injection_score"
	}
	return []Finding{{Fact: fact, Score: e.Score}}, nil
}

// ErrDetectorAlwaysFail is a test double that always errors (on_error paths).
type ErrDetectorAlwaysFail struct {
	Err error
}

func (ErrDetectorAlwaysFail) Name() string { return "always-fail" }

func (d ErrDetectorAlwaysFail) Inspect(_ *GuardContext) ([]Finding, error) {
	if d.Err != nil {
		return nil, d.Err
	}
	return nil, fmt.Errorf("detector always_fail")
}

// Detector tests load the declaration and document through the production
// path. The installed declaration already claims content-safety.
func loadDetectorTestRule(t *testing.T, loader *Loader, registry *DetectorRegistry, rule *Rule, requires ...string) *Rule {
	t.Helper()
	cap := *InstalledEngineDeclaration()
	cap.Detectors = append(append([]string{}, cap.Detectors...), rule.Detector.Ref)
	loader.SetDeclaration(&cap)
	loader.SetDetectors(registry)
	anchor := rule.Anchor
	for core, local := range cap.ProfileMap.Core {
		if local == anchor {
			anchor = core
			break
		}
	}
	loaded, _, err := loader.parseRule(rule.ID, map[string]any{
		"spec_version": "1.0", "id": rule.ID, "kind": "detector", "on": anchor, "selector": map[string]any{},
		"effect": string(rule.Effect), "when": rule.When, "detector": map[string]any{"ref": rule.Detector.Ref},
		"requires_facts": anySlice(requires),
	})
	testutil.FailErr(t, "load detector document", err)
	return loaded
}

func anySlice(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// Every declared fact takes the detector paths exactly when the content-safety
// profile, which the OAR vocabulary defines as detector observations, holds it:
// a raised detector rule restores it, detector-rule assembly skips it, and a
// detector may publish it.
func TestDetectorPathsFollowContentSafetyProfile(t *testing.T) {
	contentSafety := oarcore.StandardProfiles()[oarcopy.ProfileContentSafety].Facts
	for _, d := range factDecls {
		name := publishedName(d.name, d.tier)
		_, want := contentSafety[name]
		t.Run(name, func(t *testing.T) {
			if skipped := len(withoutDetectorFacts([]string{name})) == 0; skipped != want {
				t.Errorf("skipped by detector-rule assembly = %v, want %v", skipped, want)
			}
			gc := NewGuardContext()
			state := captureDetectorFacts(gc)
			err := ApplyFindings(gc, []Finding{{Fact: name, Score: 0.75, Value: []any{map[string]any{"kind": "test"}}}})
			if published := err == nil; published != want {
				t.Errorf("detector may publish = %v (err %v), want %v", published, err, want)
			}
			if want {
				restoreDetectorFacts(gc, state)
				if gc.Content.PromptInjectionScore != 0 || gc.Content.JailbreakScore != 0 || len(gc.Content.PIIEntities) != 0 || len(gc.Content.SecretMatches) != 0 {
					t.Errorf("restoreDetectorFacts did not restore typed Content domain for %s", name)
				}
			}
		})
	}
}
