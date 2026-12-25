package guidance_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/guidancetest"
)

func TestHintDeprecatedSuccessorValidated(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	entry, ok := cfg.HintCodes["WRITE_SCOPE_DENIED"]
	if !ok {
		t.Fatal("missing WRITE_SCOPE_DENIED")
	}
	entry.Kind, entry.Status = "hint", "deprecated"
	entry.Successor = "WRITE_BINARY_DENIED"
	cfg.HintCodes["WRITE_SCOPE_DENIED"] = entry
	testutil.FailErr(t, "ValidateHintConfig", guidancetest.ValidateHints(cfg))
}

func TestHintSuccessorUnknownRejected(t *testing.T) {
	for _, successor := range []string{"NOT_A_REAL_HINT_CODE", "WRITE_SCOPE_DENIED"} {
		cfg, err := guidance.LoadHintConfigStock()
		testutil.FailErr(t, "LoadHintConfigStock", err)
		entry := cfg.HintCodes["WRITE_SCOPE_DENIED"]
		entry.Kind, entry.Status = "hint", "deprecated"
		entry.Successor = successor
		cfg.HintCodes["WRITE_SCOPE_DENIED"] = entry
		if err := guidancetest.ValidateHints(cfg); err == nil {
			t.Errorf("successor %s was accepted", successor)
		}
	}
}

func TestHintDeprecatedSuccessorRequired(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	entry := cfg.HintCodes["WRITE_SCOPE_DENIED"]
	entry.Kind, entry.Status = "hint", "deprecated"
	entry.Successor = " "
	cfg.HintCodes["WRITE_SCOPE_DENIED"] = entry
	if err := guidancetest.ValidateHints(cfg); err == nil {
		t.Error("deprecated code without a successor was accepted")
	}
}

func TestHintBoundarySuccessorValidated(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	entry := cfg.HintCodes["WRITE_SCOPE_DENIED"]
	entry.Kind, entry.Status = "hint", "deprecated"
	entry.Successor = "approval gate agent_policy_change"
	cfg.HintCodes["WRITE_SCOPE_DENIED"] = entry
	testutil.FailErr(t, "validate boundary retirement", guidancetest.ValidateHints(cfg))
}

func TestDeprecatedCodeWithDecidingRuleRejected(t *testing.T) {
	stock, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	checked := 0
	for code, entry := range stock.HintCodes {
		if !entry.IsOAR() || entry.Kind == "hint" || code == "WRITE_SCOPE_DENIED" {
			continue
		}
		entry.Status, entry.Successor = "deprecated", "WRITE_SCOPE_DENIED"
		if err := guidancetest.ValidateHints(&guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{
			code: entry, "WRITE_SCOPE_DENIED": stock.HintCodes["WRITE_SCOPE_DENIED"],
		}}); err == nil {
			t.Errorf("%s was accepted as deprecated while its %s rule decides", code, entry.Kind)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("the stock catalog has no deciding rule")
	}
}
