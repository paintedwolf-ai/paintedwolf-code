package promptcache

import (
	"fmt"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"gopkg.in/yaml.v3"
)

// WindowSourceMode distinguishes automatic live-budget clamping from explicit
// configured window sizing.
type WindowSourceMode string

const (
	WindowSourceAuto     WindowSourceMode = "auto"
	WindowSourceExplicit WindowSourceMode = "explicit"
)

// WindowCell defines one physical-window × budget-mode sweep cell.
type WindowCell struct {
	ID                        string
	PhysicalWindowTokens      int
	Mode                      WindowSourceMode
	EffectiveLiveBudgetTokens int
	CrossesMaxLiveCeiling     bool
	CrossesContentCeilings    []string
	ExpectedOutputReserve     int
	ExpectedHeadroom          int
}

// ConfigBudgetSnapshot holds independent size allowances loaded directly from
// shipped YAML configuration files (never from candidate serializers).
type ConfigBudgetSnapshot struct {
	CoordinatorTripartiteLimitBytes int
	CoordinatorInjectsLimitBytes    int
	CoordinatorToolsLimitBytes      int
	WorkerPersonaLimitBytes         int
	WorkerToolsLimitBytes           int
	KicksLimitBytes                 int
	AgentsMDInjectMaxBytes          int

	MaxLiveBudgetTokens     int
	LiveBudgetPct           int
	BudgetTriggerPct        int
	TargetTokensPct         int
	SummaryInputTokens      int
	SummaryRetryInputTokens int
	SummaryOutputTokens     int
	ChunkTokenThreshold     int
	ChunkTargetTokens       int
	ChunkMaxPerPass         int

	FileBriefingPromptBudgetTokens int
	FileBriefingMaxOutputTokens    int

	SummarizeInputBudgetTokens int
	SummarizeWireBudgetTokens  int
}

type rawPromptBudgets struct {
	Sizes struct {
		Limits map[string]struct {
			Warn  int `yaml:"warn"`
			Limit int `yaml:"limit"`
		} `yaml:"limits"`
	} `yaml:"sizes"`
	AgentsMDInject struct {
		MaxBodyBytes int `yaml:"max_body_bytes"`
	} `yaml:"agents_md_inject"`
}

type rawCompactionConfig struct {
	LiveBudgetPct           int `yaml:"live_budget_pct"`
	MaxLiveBudgetTokens     int `yaml:"max_live_budget_tokens"`
	BudgetTriggerPct        int `yaml:"budget_trigger_pct"`
	TargetTokensPct         int `yaml:"target_tokens_pct"`
	SummaryInputTokens      int `yaml:"summary_input_tokens"`
	SummaryRetryInputTokens int `yaml:"summary_retry_input_tokens"`
	SummaryOutputTokens     int `yaml:"summary_output_tokens"`
	ChunkTokenThreshold     int `yaml:"chunk_token_threshold"`
	ChunkTargetTokens       int `yaml:"chunk_target_tokens"`
	ChunkMaxPerPass         int `yaml:"chunk_max_per_pass"`
}

type rawFileBriefingConfig struct {
	Material struct {
		PromptBudgetTokens int `yaml:"prompt_budget_tokens"`
	} `yaml:"material"`
	Generation struct {
		MaxOutputTokens int `yaml:"max_output_tokens"`
	} `yaml:"generation"`
}

type rawSummarizeConfig struct {
	Pack struct {
		InputBudgetTokens int `yaml:"input_budget_tokens"`
		WireBudgetTokens  int `yaml:"wire_budget_tokens"`
	} `yaml:"pack"`
}

// LoadConfigBudgetSnapshot decodes and validates the shipped YAML budget sources directly.
func LoadConfigBudgetSnapshot() (ConfigBudgetSnapshot, error) {
	pbBytes, err := config.Read(config.Rel("packs/painted-wolf/platform/host/prompt-budgets.yaml"))
	if err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("read prompt-budgets.yaml: %w", err)
	}
	compBytes, err := config.Read(config.Rel("packs/painted-wolf/platform/host/compaction.yaml"))
	if err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("read compaction.yaml: %w", err)
	}
	fbBytes, err := config.Read(config.Rel("packs/painted-wolf/platform/host/file-briefing.yaml"))
	if err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("read file-briefing.yaml: %w", err)
	}
	sumBytes, err := config.Read(config.Rel("packs/painted-wolf/platform/host/summarize.yaml"))
	if err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("read summarize.yaml: %w", err)
	}
	return loadConfigBudgetSnapshotFromBytes(pbBytes, compBytes, fbBytes, sumBytes)
}

func loadConfigBudgetSnapshotFromBytes(pbBytes, compBytes, fbBytes, sumBytes []byte) (ConfigBudgetSnapshot, error) {
	var pb rawPromptBudgets
	if err := yaml.Unmarshal(pbBytes, &pb); err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("decode prompt-budgets.yaml: %w", err)
	}
	var comp rawCompactionConfig
	if err := yaml.Unmarshal(compBytes, &comp); err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("decode compaction.yaml: %w", err)
	}
	var fb rawFileBriefingConfig
	if err := yaml.Unmarshal(fbBytes, &fb); err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("decode file-briefing.yaml: %w", err)
	}
	var sum rawSummarizeConfig
	if err := yaml.Unmarshal(sumBytes, &sum); err != nil {
		return ConfigBudgetSnapshot{}, fmt.Errorf("decode summarize.yaml: %w", err)
	}
	requiredSizeKeys := []string{
		"coordinator_tripartite",
		"coordinator_injects",
		"coordinator_tool_surfaces",
		"worker_personas",
		"worker_tool_surfaces",
		"kicks",
	}
	for _, k := range requiredSizeKeys {
		lim, ok := pb.Sizes.Limits[k]
		if !ok || lim.Limit <= 0 {
			return ConfigBudgetSnapshot{}, fmt.Errorf("prompt-budgets.yaml missing or non-positive sizes.limits.%s.limit", k)
		}
	}
	if pb.AgentsMDInject.MaxBodyBytes <= 0 {
		return ConfigBudgetSnapshot{}, fmt.Errorf("prompt-budgets.yaml missing or non-positive agents_md_inject.max_body_bytes")
	}
	requiredPos := []struct {
		name string
		val  int
	}{
		{"compaction.live_budget_pct", comp.LiveBudgetPct},
		{"compaction.max_live_budget_tokens", comp.MaxLiveBudgetTokens},
		{"compaction.budget_trigger_pct", comp.BudgetTriggerPct},
		{"compaction.target_tokens_pct", comp.TargetTokensPct},
		{"compaction.summary_input_tokens", comp.SummaryInputTokens},
		{"compaction.summary_retry_input_tokens", comp.SummaryRetryInputTokens},
		{"compaction.summary_output_tokens", comp.SummaryOutputTokens},
		{"compaction.chunk_token_threshold", comp.ChunkTokenThreshold},
		{"compaction.chunk_target_tokens", comp.ChunkTargetTokens},
		{"compaction.chunk_max_per_pass", comp.ChunkMaxPerPass},
		{"file-briefing.material.prompt_budget_tokens", fb.Material.PromptBudgetTokens},
		{"file-briefing.generation.max_output_tokens", fb.Generation.MaxOutputTokens},
		{"summarize.pack.input_budget_tokens", sum.Pack.InputBudgetTokens},
		{"summarize.pack.wire_budget_tokens", sum.Pack.WireBudgetTokens},
	}
	for _, req := range requiredPos {
		if req.val <= 0 {
			return ConfigBudgetSnapshot{}, fmt.Errorf("missing or non-positive required budget key %s", req.name)
		}
	}
	for _, pct := range []struct {
		name string
		val  int
	}{
		{"compaction.live_budget_pct", comp.LiveBudgetPct},
		{"compaction.budget_trigger_pct", comp.BudgetTriggerPct},
		{"compaction.target_tokens_pct", comp.TargetTokensPct},
	} {
		if pct.val > 100 {
			return ConfigBudgetSnapshot{}, fmt.Errorf("budget percentage %s=%d exceeds 100", pct.name, pct.val)
		}
	}
	return ConfigBudgetSnapshot{
		CoordinatorTripartiteLimitBytes: pb.Sizes.Limits["coordinator_tripartite"].Limit,
		CoordinatorInjectsLimitBytes:    pb.Sizes.Limits["coordinator_injects"].Limit,
		CoordinatorToolsLimitBytes:      pb.Sizes.Limits["coordinator_tool_surfaces"].Limit,
		WorkerPersonaLimitBytes:         pb.Sizes.Limits["worker_personas"].Limit,
		WorkerToolsLimitBytes:           pb.Sizes.Limits["worker_tool_surfaces"].Limit,
		KicksLimitBytes:                 pb.Sizes.Limits["kicks"].Limit,
		AgentsMDInjectMaxBytes:          pb.AgentsMDInject.MaxBodyBytes,
		MaxLiveBudgetTokens:             comp.MaxLiveBudgetTokens,
		LiveBudgetPct:                   comp.LiveBudgetPct,
		BudgetTriggerPct:                comp.BudgetTriggerPct,
		TargetTokensPct:                 comp.TargetTokensPct,
		SummaryInputTokens:              comp.SummaryInputTokens,
		SummaryRetryInputTokens:         comp.SummaryRetryInputTokens,
		SummaryOutputTokens:             comp.SummaryOutputTokens,
		ChunkTokenThreshold:             comp.ChunkTokenThreshold,
		ChunkTargetTokens:               comp.ChunkTargetTokens,
		ChunkMaxPerPass:                 comp.ChunkMaxPerPass,
		FileBriefingPromptBudgetTokens:  fb.Material.PromptBudgetTokens,
		FileBriefingMaxOutputTokens:     fb.Generation.MaxOutputTokens,
		SummarizeInputBudgetTokens:      sum.Pack.InputBudgetTokens,
		SummarizeWireBudgetTokens:       sum.Pack.WireBudgetTokens,
	}, nil
}

// WorkloadScript pins the canonical turns, payloads, events, and behavioral
// outcomes for one scripted PC03 workload.
type WorkloadScript struct {
	ID                       string
	Description              string
	Mode                     string // "implement" or "ask"
	TotalModelCalls          int
	RootGuidanceBytes        int
	NestedGuidanceDirs       []string
	ToolResultMinBytes       int
	ToolResultMaxBytes       int
	WideBatchToolCount       int
	FullReductionCount       int
	LateEnrichmentCount      int
	WarmPredictionCount      int
	ParkedVerificationSteps  int
	WorkerCount              int
	RestartAtCall            int
	IdleGapMinutes           int
	ConcurrentUtilityVariant bool
	LocalSummarizeInvoked    bool
	Equivalence              EquivalenceOracle
}

// EquivalenceOracle defines the required behavioral outcome that must pass
// before cost comparison is permitted.
type EquivalenceOracle struct {
	RequiredToolEffects       []string
	RecallableHandleCount     int
	LatestUserIntentPreserved bool
	ExpectedWorkerCompletions int
	MaxStalledSteps           int
}

// ProducerOccurrenceAllowance pins the independent send inventory and size
// allowance for one SessionProducerKind within a workload/window cell.
type ProducerOccurrenceAllowance struct {
	Kind                       modelcall.SessionProducerKind
	Purpose                    string
	CorrelationPrefix          string
	ExpectedAttempts           int
	ExpectedSends              int
	ExpectedPreSendRefusals    int
	AllowedRetrySteps          []int
	ExpectedRefusalCode        string
	MaxInputTokensPerSend      int
	PayloadAllowanceTokens     int
	InstructionAllowanceTokens int
	FramingAllowanceTokens     int
	MaxOutputTokensPerSend     int
	BudgetSource               string
	UsesResidualRouteCap       bool
}

// SplitGroupSpec pins adapter split/group identities, wrapper budgets, and
// eligible checkpoint boundaries independently of candidate serializers.
type SplitGroupSpec struct {
	RouteKind               string // "direct_claude" or "automatic_prefix"
	GroupIDs                []string
	WrapperOverheadTokens   int
	RepeatedBlockCount      int
	EligibleCheckpointTiers []string
}

// LocalSummarizeExpectation pins local summarize activation without inventing
// a provider send.
type LocalSummarizeExpectation struct {
	Activated               bool
	ActualProducerPath      string
	InputBudgetTokens       int
	WireBudgetTokens        int
	ProviderSendCount       int // must always be 0
	ModelVisiblePayloadMax  int
	PreservesRecallPointers bool
}

// UnresolvedAssumption documents explicit dependencies pending PC01/PC02/PC04+.
type UnresolvedAssumption struct {
	ID          string
	Dependency  string
	Description string
}

// AllowanceManifest is the complete independent oracle for one workload/window cell.
type AllowanceManifest struct {
	WorkloadID     string
	WindowCellID   string
	Script         WorkloadScript
	Window         WindowCell
	Equivalence    EquivalenceOracle
	SendInventory  []ProducerOccurrenceAllowance
	SplitGroups    []SplitGroupSpec
	LocalSummarize LocalSummarizeExpectation
	Assumptions    []UnresolvedAssumption
}
