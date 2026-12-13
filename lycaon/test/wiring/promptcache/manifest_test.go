package promptcache

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoadConfigBudgetSnapshotMatchesShippedConfigs(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load shipped config budgets", err)

	if cfg.MaxLiveBudgetTokens != 196608 {
		t.Fatalf("MaxLiveBudgetTokens = %d, want 196608", cfg.MaxLiveBudgetTokens)
	}
	if cfg.SummaryInputTokens != 8192 || cfg.SummaryRetryInputTokens != 3072 {
		t.Fatalf("summary input/retry = %d/%d, want 8192/3072", cfg.SummaryInputTokens, cfg.SummaryRetryInputTokens)
	}
	if cfg.FileBriefingPromptBudgetTokens != 1800 {
		t.Fatalf("FileBriefingPromptBudgetTokens = %d, want 1800", cfg.FileBriefingPromptBudgetTokens)
	}
	if cfg.SummarizeInputBudgetTokens != 2200 || cfg.SummarizeWireBudgetTokens != 2400 {
		t.Fatalf("summarize pack/wire = %d/%d, want 2200/2400", cfg.SummarizeInputBudgetTokens, cfg.SummarizeWireBudgetTokens)
	}
	if cfg.AgentsMDInjectMaxBytes <= 18*1024 {
		t.Fatalf("AgentsMDInjectMaxBytes = %d must accommodate 18 KB root guidance", cfg.AgentsMDInjectMaxBytes)
	}
}

func TestAllowanceMatrixCompletenessAndIndependence(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load config budget snapshot", err)

	matrix, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "build allowance matrix", err)

	if len(matrix) != 24 {
		t.Fatalf("matrix cell count = %d, want 4 workloads x 6 window cells = 24", len(matrix))
	}

	sawExplicitAboveMaxLive := false
	for _, m := range matrix {
		if m.WorkloadID == "" || m.WindowCellID == "" {
			t.Fatalf("manifest missing identity: %+v", m)
		}
		if len(m.Equivalence.RequiredToolEffects) == 0 || !m.Equivalence.LatestUserIntentPreserved {
			t.Fatalf("%s/%s missing equivalence oracle requirements", m.WorkloadID, m.WindowCellID)
		}
		if len(m.SendInventory) == 0 {
			t.Fatalf("%s/%s has empty send inventory", m.WorkloadID, m.WindowCellID)
		}
		if len(m.SplitGroups) < 2 {
			t.Fatalf("%s/%s must declare direct_claude and automatic_prefix split groups", m.WorkloadID, m.WindowCellID)
		}
		if m.LocalSummarize.ProviderSendCount != 0 {
			t.Fatalf("%s/%s local summarize invented %d provider sends, want 0", m.WorkloadID, m.WindowCellID, m.LocalSummarize.ProviderSendCount)
		}
		if m.LocalSummarize.InputBudgetTokens != 2200 || m.LocalSummarize.WireBudgetTokens != 2400 {
			t.Fatalf("%s/%s local summarize budgets = %d/%d, want 2200/2400",
				m.WorkloadID, m.WindowCellID, m.LocalSummarize.InputBudgetTokens, m.LocalSummarize.WireBudgetTokens)
		}
		if m.Window.CrossesMaxLiveCeiling {
			sawExplicitAboveMaxLive = true
			if m.Window.EffectiveLiveBudgetTokens <= cfg.MaxLiveBudgetTokens {
				t.Fatalf("%s/%s explicit cell live budget = %d, must exceed maxLive %d",
					m.WorkloadID, m.WindowCellID, m.Window.EffectiveLiveBudgetTokens, cfg.MaxLiveBudgetTokens)
			}
		}
		for _, item := range m.SendInventory {
			if item.ExpectedAttempts != item.ExpectedSends+item.ExpectedPreSendRefusals {
				t.Fatalf("%s/%s %s attempts=%d != sends(%d)+refusals(%d)",
					m.WorkloadID, m.WindowCellID, item.Kind, item.ExpectedAttempts, item.ExpectedSends, item.ExpectedPreSendRefusals)
			}
			if item.CorrelationPrefix == "" {
				t.Fatalf("%s/%s %s missing correlation prefix", m.WorkloadID, m.WindowCellID, item.Kind)
			}
			if item.MaxInputTokensPerSend <= 0 {
				t.Fatalf("%s/%s %s has non-positive input allowance %d",
					m.WorkloadID, m.WindowCellID, item.Kind, item.MaxInputTokensPerSend)
			}
			if item.BudgetSource == "" {
				t.Fatalf("%s/%s %s missing independent budget source", m.WorkloadID, m.WindowCellID, item.Kind)
			}
			if item.InstructionAllowanceTokens <= 0 || item.FramingAllowanceTokens <= 0 {
				t.Fatalf("%s/%s %s missing instruction/framing allowance (%d/%d)",
					m.WorkloadID, m.WindowCellID, item.Kind, item.InstructionAllowanceTokens, item.FramingAllowanceTokens)
			}
			if item.PayloadAllowanceTokens < 0 || item.PayloadAllowanceTokens > item.MaxInputTokensPerSend {
				t.Fatalf("%s/%s %s invalid payload allowance %d (max %d)",
					m.WorkloadID, m.WindowCellID, item.Kind, item.PayloadAllowanceTokens, item.MaxInputTokensPerSend)
			}
		}
		if len(m.Assumptions) == 0 {
			t.Fatalf("%s/%s must document unresolved PC01/PC02 assumptions", m.WorkloadID, m.WindowCellID)
		}
	}
	if !sawExplicitAboveMaxLive {
		t.Fatal("window sweep must include at least one legal explicit cell above maxLive = 196608")
	}
}
