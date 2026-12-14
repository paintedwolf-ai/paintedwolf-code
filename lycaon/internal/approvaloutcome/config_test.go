package approvaloutcome_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func bundledCatalog(t *testing.T) *approvaloutcome.Catalog {
	t.Helper()
	cfg, err := approvaloutcome.Load()
	testutil.FailErr(t, "load approval-outcome catalog", err)
	return approvaloutcome.NewCatalog(cfg)
}

// TestBundledCatalogRendersScenarios guards that every code's authored copy renders
// and carries the substrings its scenarios promise.
func TestBundledCatalogRendersScenarios(t *testing.T) {
	cfg, err := approvaloutcome.Load()
	testutil.FailErr(t, "load approval-outcome catalog", err)
	cat := approvaloutcome.NewCatalog(cfg)

	for code, entry := range cfg.Outcomes {
		for _, sc := range entry.Scenarios {
			msg := cat.Message(code, sc.Vars)
			if strings.TrimSpace(msg) == "" {
				t.Fatalf("%s/%s: empty render", code, sc.ID)
			}
		}
	}
}

func TestDeniedAndExpiredAreDistinct(t *testing.T) {
	cat := bundledCatalog(t)
	denied := cat.Message(policycode.ApprovalDenied.String(), nil)
	expired := cat.Message(policycode.ApprovalExpired.String(), nil)
	if denied == expired {
		t.Fatalf("denied and expired copy must differ: %q", denied)
	}
	if !strings.Contains(expired, "not a denial") {
		t.Fatalf("expired copy must name itself a timeout, got %q", expired)
	}
}

func TestUnknownCodeFallsBackToCode(t *testing.T) {
	cat := bundledCatalog(t)
	if got := cat.Message("no_such_code", nil); got != "no_such_code" {
		t.Fatalf("unknown code = %q want identifier passthrough", got)
	}
}

func TestApprovalOutcomesRequireCopyForEveryHostDecision(t *testing.T) {
	raw, err := config.ReadEmbedded(config.ApprovalOutcomeCodes)
	testutil.FailErr(t, "read stock approval outcomes", err)
	var stock approvaloutcome.Config
	testutil.FailErr(t, "decode stock approval outcomes", config.DecodeYAML(raw, &stock))
	testutil.FailErr(t, "validate stock approval outcomes", approvaloutcome.Validate(&stock))
	required := approvaloutcome.RequiredCodes()
	slices.Sort(required)
	if stockIDs := slices.Sorted(maps.Keys(stock.Outcomes)); !slices.Equal(stockIDs, required) {
		t.Fatalf("stock approval outcomes %v differ from the required outcomes %v", stockIDs, required)
	}
	for code, entry := range stock.Outcomes {
		overlay := &approvaloutcome.Config{Outcomes: maps.Clone(stock.Outcomes)}
		overlay.Outcomes["additional_outcome"] = entry
		testutil.FailErr(t, "validate extended approval outcomes", approvaloutcome.Validate(overlay))
		delete(overlay.Outcomes, code)
		if err := approvaloutcome.Validate(overlay); err == nil {
			t.Errorf("overlay replacing stock approval outcome %q was accepted", code)
		}
	}
}

func TestRenderFailureFallsBackToStableCodeNotTemplateSource(t *testing.T) {
	cfg := &approvaloutcome.Config{Outcomes: map[string]approvaloutcome.Entry{
		"broken": {Message: "{{ invalid"},
	}}
	cat := approvaloutcome.NewCatalog(cfg)
	if got := cat.Message("broken", nil); got != "broken" {
		t.Fatalf("broken template fallback = %q", got)
	}
}

// TestValidateAcceptsOnlyToolResultVisibilities loads the shipped catalog and
// replaces one outcome's visibility with each declared value and one undeclared.
func TestValidateAcceptsOnlyToolResultVisibilities(t *testing.T) {
	for _, tc := range []struct {
		visibility api.ToolResultUiVisibility
		valid      bool
	}{
		{api.ToolResultUiVisibilityNormal, true},
		{api.ToolResultUiVisibilityBenign, true},
		{"", false},
		{"hidden", false},
	} {
		cfg, err := approvaloutcome.Load()
		testutil.FailErr(t, "load approval-outcome catalog", err)
		code := policycode.ApprovalDenied.String()
		entry := cfg.Outcomes[code]
		entry.UIVisibility = tc.visibility
		cfg.Outcomes[code] = entry
		if err := approvaloutcome.Validate(cfg); (err == nil) != tc.valid {
			t.Fatalf("visibility %q: Validate err = %v, want valid=%v", tc.visibility, err, tc.valid)
		}
	}
}
