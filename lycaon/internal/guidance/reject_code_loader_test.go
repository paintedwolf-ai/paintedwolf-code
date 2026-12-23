package guidance_test

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcopy/oarcopytest"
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
	entry.Status = "deprecated"
	entry.Successor = "WRITE_BINARY_DENIED"
	cfg.HintCodes["WRITE_SCOPE_DENIED"] = entry
	testutil.FailErr(t, "ValidateHintConfig", guidancetest.ValidateHints(cfg))
}

func TestHintSuccessorUnknownRejected(t *testing.T) {
	for _, successor := range []string{"NOT_A_REAL_HINT_CODE", "WRITE_SCOPE_DENIED"} {
		cfg, err := guidance.LoadHintConfigStock()
		testutil.FailErr(t, "LoadHintConfigStock", err)
		entry := cfg.HintCodes["WRITE_SCOPE_DENIED"]
		entry.Status = "deprecated"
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
	entry.Status = "deprecated"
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
	entry.Status = "deprecated"
	entry.Successor = "approval gate agent_policy_change"
	cfg.HintCodes["WRITE_SCOPE_DENIED"] = entry
	testutil.FailErr(t, "validate boundary retirement", guidancetest.ValidateHints(cfg))
}

// A scenario that hands an executable fact over as text would render a
// command or call no encoder built; the policy fails to load instead, for
// every executable fact, while the shipped structured fixture loads.
func TestScenarioTextForAnExecutableFactFailsToLoad(t *testing.T) {
	shipped, err := os.ReadFile(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "policy", "WATCH_TERMINAL.yaml"))
	testutil.FailErr(t, "read WATCH_TERMINAL", err)
	load := func(body string) error {
		dir := t.TempDir()
		testutil.FailErr(t, "write policy", os.WriteFile(filepath.Join(dir, "WATCH_TERMINAL.yaml"), []byte(body), 0o600))
		_, err := guidance.LoadHintConfig(extpacks.OnDisk(dir))
		return err
	}
	testutil.FailErr(t, "load the shipped structured fixture", load(string(shipped)))
	const anchor = "      handle: watch-1\n"
	if !strings.Contains(string(shipped), anchor) {
		t.Fatal("WATCH_TERMINAL scenario no longer names handle watch-1")
	}
	facts := make([]string, 0, len(oarcopytest.ExecutableFacts()))
	for fact := range oarcopytest.ExecutableFacts() {
		facts = append(facts, fact)
	}
	sort.Strings(facts)
	const handCall = "\"`watch_control(handle=\\\"watch-1\\\", operation=\\\"inspect\\\")`\""
	for _, fact := range facts {
		body := strings.Replace(string(shipped), anchor, anchor+"      "+fact+": "+handCall+"\n", 1)
		if fact == "watch_inspect_call" { // the shipped scenario already sets it
			body = strings.Replace(string(shipped), "watch_inspect_call: {tool: watch_control, args: {handle: watch-1, operation: inspect}}", "watch_inspect_call: "+handCall, 1)
		}
		err := load(body)
		if err == nil || !strings.Contains(err.Error(), fact) {
			t.Errorf("text for executable fact %s loaded (err %v)", fact, err)
		}
	}
}
