package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/agentpolicy"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/history"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
	"gopkg.in/yaml.v3"
)

// PC11ReferenceCeilingViolation localizes one independent reference ceiling
// gate failure to exact cell, step, invariant, metric, observed/allowed values,
// and primary cause.
type PC11ReferenceCeilingViolation struct {
	CellID       string `json:"cell_id"`
	StepIndex    int    `json:"step_index"`
	Invariant    string `json:"invariant"`
	Metric       string `json:"metric"`
	Observed     string `json:"observed"`
	Allowed      string `json:"allowed"`
	PrimaryCause string `json:"primary_cause"`
	Detail       string `json:"detail"`
}

// PC11ReferenceCheckpointCost records observed vs allowed cumulative cost at
// one scripted workload checkpoint.
type PC11ReferenceCheckpointCost struct {
	Checkpoint    string                `json:"checkpoint"`
	StepIndex     int                   `json:"step_index"`
	CandidateCost *PairedReplayRational `json:"candidate_cost,omitempty"`
	ReferenceCost *PairedReplayRational `json:"reference_cost,omitempty"`
	WithinCeiling bool                  `json:"within_ceiling"`
}

// PC11ReferenceDerivationInputs records the static YAML, profile, and workload
// inputs used to drive the independent reference oracle (zero dependence on
// observed candidate usage or historical baseline cost).
type PC11ReferenceDerivationInputs struct {
	Workload                     string `json:"workload"`
	WindowMode                   string `json:"window_mode"`
	Route                        string `json:"route"`
	Model                        string `json:"model"`
	TariffName                   string `json:"tariff_name"`
	PhysicalWindowTokens         int    `json:"physical_window_tokens"`
	EffectiveLiveBudgetTokens    int    `json:"effective_live_budget_tokens"`
	MaxForegroundInputTokens     int    `json:"max_foreground_input_tokens"`
	PhysicalResidualTokens       int    `json:"physical_residual_tokens"`
	FramingAllowanceTokens       int    `json:"framing_allowance_tokens"`
	ScriptedStandingTokens       int    `json:"scripted_standing_tokens"`
	ScriptedStandingDriverTokens int    `json:"scripted_standing_driver_tokens"`
	ScriptedVolatileTailTokens   int    `json:"scripted_volatile_tail_tokens"`
	MaxLiveHistoryRows           int    `json:"max_live_history_rows"`
	MinEligiblePrefixTokens      int    `json:"min_eligible_prefix_tokens"`
	ExpectedCoordCalls           int    `json:"expected_coord_calls"`
	ExpectedWorkerCalls          int    `json:"expected_worker_calls"`
	ExpectedMinUtilityCalls      int    `json:"expected_min_utility_calls"`
}

// PC11ReferenceObserved summarizes simulator-replayed metrics for one cell.
type PC11ReferenceObserved struct {
	TotalCost                   *PairedReplayRational         `json:"total_cost,omitempty"`
	ReadRatio                   string                        `json:"read_ratio,omitempty"`
	ReadNotApplicable           bool                          `json:"read_not_applicable,omitempty"`
	WriteAmp                    string                        `json:"write_amp,omitempty"`
	WriteAmpNotApplicable       bool                          `json:"write_amp_not_applicable,omitempty"`
	Bins                        PairedReplayTokenBins         `json:"bins"`
	CheckpointCosts             []PC11ReferenceCheckpointCost `json:"checkpoint_costs"`
	StandingTierHits            int                           `json:"standing_tier_hits"`
	StandingTierRequired        int                           `json:"standing_tier_required"`
	HistoryTierHits             int                           `json:"history_tier_hits"`
	HistoryTierRequired         int                           `json:"history_tier_required"`
	VolatileTailViolations      int                           `json:"volatile_tail_violations"`
	ExchangesEvaluated          int                           `json:"exchanges_evaluated"`
	EligibleStandingDemandTotal int                           `json:"eligible_standing_demand_total"`
	EligibleHistoryDemandTotal  int                           `json:"eligible_history_demand_total"`
}

// PC11AuthorizedCutStep records one independently authorized history cut in the
// scripted workload plan (coordinator occurrence, physical dispatch step,
// trigger cause, dropped/replacement/retained row counts) for auditability.
type PC11AuthorizedCutStep struct {
	CoordOccurrence int    `json:"coord_occurrence"`
	PhysicalStep    int    `json:"physical_step"`
	Trigger         string `json:"trigger"`
	DroppedRows     int    `json:"dropped_rows"`
	ReplacementRows int    `json:"replacement_rows"`
	RetainedRows    int    `json:"retained_rows"`
}

// PC11ReferenceAllowed summarizes the independently derived ceilings, floors,
// and auditable cut schedule computed by EvaluateWorkloadCost for one cell.
type PC11ReferenceAllowed struct {
	TotalCeiling              *PairedReplayRational         `json:"total_ceiling,omitempty"`
	CheckpointCeilings        []PC11ReferenceCheckpointCost `json:"checkpoint_ceilings"`
	ReadFloorTokens           int                           `json:"read_floor_tokens"`
	ReadFloorRatio            string                        `json:"read_floor_ratio,omitempty"`
	MaxWriteAmpRatio          string                        `json:"max_write_amp_ratio"`
	MaxVolatileTailViolations int                           `json:"max_volatile_tail_violations"`
	MaxForegroundInputTokens  int                           `json:"max_foreground_input_tokens"`
	AuthorizedCutCount        int                           `json:"authorized_cut_count"`
	FirstAuthorizedCutStep    int                           `json:"first_authorized_cut_step"`
	AuthorizedCutSteps        []PC11AuthorizedCutStep       `json:"authorized_cut_steps,omitempty"`
	DerivationInputs          PC11ReferenceDerivationInputs `json:"derivation_inputs"`
}

// PC11ReferenceCeilingCellReport is one cell's independent reference ceiling
// qualification verdict.
type PC11ReferenceCeilingCellReport struct {
	CellID     string                          `json:"cell_id"`
	Workload   string                          `json:"workload"`
	WindowMode string                          `json:"window_mode"`
	Route      string                          `json:"route"`
	Model      string                          `json:"model"`
	Passed     bool                            `json:"passed"`
	Observed   PC11ReferenceObserved           `json:"observed"`
	Allowed    PC11ReferenceAllowed            `json:"allowed"`
	Violations []PC11ReferenceCeilingViolation `json:"violations"`
}

// PC11ReferenceCeilingReport is the top-level structured JSON artifact emitted
// to PW_REFERENCE_CEILING_REPORT_OUT.
type PC11ReferenceCeilingReport struct {
	EvidenceLabel     string                           `json:"evidence_label"`
	TariffLabel       string                           `json:"tariff_label"`
	CounterLabel      string                           `json:"counter_label"`
	CounterIdentity   string                           `json:"counter_identity"`
	PriceScheduleName string                           `json:"price_schedule_name"`
	CandidateDir      string                           `json:"candidate_dir"`
	ExpectedCells     int                              `json:"expected_cells"`
	EvaluatedCells    int                              `json:"evaluated_cells"`
	PassedCells       int                              `json:"passed_cells"`
	FailedCells       int                              `json:"failed_cells"`
	Cells             []PC11ReferenceCeilingCellReport `json:"cells"`
}

// pc11ScriptedStepSpec defines one independently scripted exchange's upper
// allowances and minimum stable content — NEVER derived from candidate wire
// bodies or observed prefix mismatches.
type pc11ScriptedStepSpec struct {
	producer                      modelcall.SessionProducerKind
	occurrenceIndex               int // 1-based within producer (or within worker session)
	workerOrdinal                 int // 1..3 for worker_fanout workers; 0 otherwise
	streamKey                     string
	checkpoint                    string
	standingWriteCapTokens        int
	minStableStandingTokens       int
	newHistoryCapTokens           int
	newHistoryBindingTokens       int
	newHistoryFitBindingTokens    int
	minStableHistoryPerTurn       int
	volatileTailTokens            int  // Decision 001 uncached volatile tail content (separate from framing)
	framingAllowanceTokens        int  // wire framing/envelope allowance (no double-counting with volatile tail)
	authorizedStandingTransition  bool // Decision 003 warm standing key change
	authorizedCut                 bool
	retainedCapAfterCut           int
	retainedMinAfterCut           int
	expectedLeadingOmissionNotice string // host-rendered pre-opener [1..chrome] notice on authorized cut
	stepGap                       time.Duration
}

// pc11ScriptedWorkloadPlan is a 100% candidate-independent scripted plan for
// one cell. Built strictly from shipped repo/fixture sources and YAML budgets,
// so the same script always produces bit-for-bit identical reference ceilings.
type pc11ScriptedWorkloadPlan struct {
	inputs                 PC11ReferenceDerivationInputs
	authorizedCutCount     int
	firstAuthorizedCutStep int
	authorizedCutSteps     []PC11AuthorizedCutStep
	steps                  []pc11ScriptedStepSpec
}

type pc11StreamResidency struct {
	standingResident  bool
	standingCapTokens int
	standingMinTokens int
	standingExpiresAt time.Time
	historyCapTokens  int
	historyMinTokens  int
	historyExpiresAt  time.Time
}

type pc11ReferenceTierBounds struct {
	streamKey                      string
	authorizedStandingTransition   bool
	minStandingNeed                int
	minHistoryNeed                 int
	expectedLeadingOmissionNotice  string
	authorizedStandingSystemHashes []string
}

func pc11AlignAutomaticRead(tokens, minEligible, blockSize int) int {
	if tokens < minEligible {
		return 0
	}
	if blockSize > 1 {
		return (tokens / blockSize) * blockSize
	}
	return tokens
}

// pc11AutomaticHistoryGuaranteesBlockCrossingExact reports whether adding
// historyTokens after an EXACT standingTokens length crosses at least one
// automatic-prefix block boundary strictly past standingTokens.
func pc11AutomaticHistoryGuaranteesBlockCrossingExact(standingTokens, historyTokens, minEligible, blockSize int) bool {
	if standingTokens <= 0 || historyTokens <= 0 {
		return false
	}
	alignedTotal := pc11AlignAutomaticRead(standingTokens+historyTokens, minEligible, blockSize)
	alignedStanding := pc11AlignAutomaticRead(standingTokens, minEligible, blockSize)
	return alignedTotal > alignedStanding && alignedTotal > standingTokens
}

// pc11AutomaticHistoryGuaranteesBlockCrossing reports whether historyMin is
// guaranteed to cross a block boundary strictly past standing across ALL
// possible standing residues when only a standing lower bound is known.
func pc11AutomaticHistoryGuaranteesBlockCrossing(standingMin, historyMin, minEligible, blockSize int) bool {
	if standingMin <= 0 || historyMin <= 0 {
		return false
	}
	if standingMin+historyMin < minEligible {
		return false
	}
	if blockSize > 1 {
		return historyMin >= blockSize
	}
	return true
}

func wireStandingSectionTokens(parsed *promptcachesim.ParsedRequest) int {
	if parsed == nil {
		return 0
	}
	total := 0
	for _, pos := range parsed.Positions {
		if pos.Section == promptcachesim.LocationTools || pos.Section == promptcachesim.LocationSystem {
			total += pos.Tokens
			continue
		}
		break
	}
	return total
}

// pc11LeadingSystemHashes returns the ContentHash sequence of every leading
// LocationSystem position (skipping leading LocationTools, stopping at the
// first non-(Tools|System) position).
func pc11LeadingSystemHashes(parsed *promptcachesim.ParsedRequest) []string {
	if parsed == nil {
		return nil
	}
	var out []string
	for _, pos := range parsed.Positions {
		if pos.Section == promptcachesim.LocationTools {
			continue
		}
		if pos.Section == promptcachesim.LocationSystem {
			out = append(out, pos.ContentHash)
			continue
		}
		break
	}
	return out
}

// pc11MatchedLeadingOmissionNoticeTokens returns the token count of the single
// additional trailing LocationSystem block ONLY when:
//  1. Both expectedNotice and authorizedStandingHashes are nonempty.
//  2. The leading LocationSystem sequence has exact length len(authorizedStandingHashes)+1
//     (proving no standing block was replaced or omitted).
//  3. Every prefix block [0..len(authorizedStandingHashes)-1] matches the
//     authorized standing ContentHash sequence in exact order (proving the full
//     authorized standing sequence remains intact).
//  4. The final additional block at index len(authorizedStandingHashes) matches
//     expectedNotice exactly.
//
// Any collision, replacement, mutation, or extra text fails closed (returns 0).
func pc11MatchedLeadingOmissionNoticeTokens(parsed *promptcachesim.ParsedRequest, expectedNotice string, authorizedStandingHashes []string) int {
	if parsed == nil || expectedNotice == "" || len(authorizedStandingHashes) == 0 {
		return 0
	}
	var sysPos []promptcachesim.WirePosition
	for _, pos := range parsed.Positions {
		if pos.Section == promptcachesim.LocationTools {
			continue
		}
		if pos.Section == promptcachesim.LocationSystem {
			sysPos = append(sysPos, pos)
			continue
		}
		break
	}
	if len(sysPos) != len(authorizedStandingHashes)+1 {
		return 0
	}
	for i, wantHash := range authorizedStandingHashes {
		if sysPos[i].ContentHash != wantHash {
			return 0
		}
	}
	extra := sysPos[len(authorizedStandingHashes)]
	if extra.RawText == expectedNotice {
		return extra.Tokens
	}
	return 0
}

func extractPC11TierHits(
	intervals []promptcachesim.IntervalRecord,
	parsed *promptcachesim.ParsedRequest,
	profile promptcachesim.ResolvedProfile,
	bounds pc11ReferenceTierBounds,
) map[string]bool {
	readPrefixEnd := 0
	for _, iv := range intervals {
		if iv.Bin == "read" && iv.StartTokens == readPrefixEnd && iv.EndTokens > readPrefixEnd {
			readPrefixEnd = iv.EndTokens
		}
	}
	wireStandingEnd := wireStandingSectionTokens(parsed)
	hits := make(map[string]bool, 2)

	if profile.Lookup == promptcachesim.LookupAutomaticPrefix {
		blockSize := 0
		if profile.Residency != nil {
			blockSize = profile.Residency.BlockSizeTokens
		}
		minEligible := profile.Bounds.MinEligible
		standingMin := pc11AlignAutomaticRead(bounds.minStandingNeed, minEligible, blockSize)
		standingSectionEnd := max(0, wireStandingEnd-pc11MatchedLeadingOmissionNoticeTokens(parsed, bounds.expectedLeadingOmissionNotice, bounds.authorizedStandingSystemHashes))
		wireStandingNeed := pc11AlignAutomaticRead(standingSectionEnd, minEligible, blockSize)
		if standingMin > 0 && readPrefixEnd >= standingMin && readPrefixEnd >= wireStandingNeed {
			hits["standing"] = true
		}
		// Keep the unmodified wireStandingEnd for actual history coverage so a read
		// ending within the leading system preamble never satisfies history.
		if readPrefixEnd > wireStandingEnd {
			expectedAligned := pc11AlignAutomaticRead(wireStandingEnd+bounds.minHistoryNeed, minEligible, blockSize)
			if bounds.minHistoryNeed == 0 || expectedAligned <= wireStandingEnd || readPrefixEnd >= expectedAligned {
				hits["history"] = true
			}
		}
		return hits
	}

	if bounds.minStandingNeed > 0 && readPrefixEnd >= bounds.minStandingNeed && readPrefixEnd >= wireStandingEnd {
		hits["standing"] = true
	}
	if bounds.minHistoryNeed > 0 && readPrefixEnd > wireStandingEnd && (readPrefixEnd-wireStandingEnd) >= bounds.minHistoryNeed {
		hits["history"] = true
	}
	return hits
}

func pc11CheckpointLabel(workload, producer string, coordStep, workerStep int) string {
	switch workload {
	case "review_short":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 20 || coordStep == 40) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
	case "implementation_long":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 100 || coordStep == 200 || coordStep == 300) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
	case "restart_mid_session":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 150 || coordStep == 300) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
	case "worker_fanout":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 5) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
		if producer == string(modelcall.ProducerWorker) && workerStep == 6 {
			return "workers_complete"
		}
	default:
	}
	return ""
}

func lookupAllowanceManifest(
	manifests []AllowanceManifest,
	workload, windowMode string,
) (AllowanceManifest, error) {
	for _, m := range manifests {
		if m.WorkloadID == workload && m.WindowCellID == windowMode {
			return m, nil
		}
	}
	return AllowanceManifest{}, fmt.Errorf("allowance manifest missing for %s/%s", workload, windowMode)
}

func findProducerAllowance(
	inv []ProducerOccurrenceAllowance,
	kind modelcall.SessionProducerKind,
) (ProducerOccurrenceAllowance, bool) {
	for _, item := range inv {
		if item.Kind == kind {
			return item, true
		}
	}
	return ProducerOccurrenceAllowance{}, false
}

func pc11CountShippedFiles(counter promptcachesim.UnitCounter, relPaths ...string) (int, error) {
	total := 0
	for _, rel := range relPaths {
		raw, err := config.Read(config.Rel(rel))
		if err != nil {
			return 0, fmt.Errorf("read shipped prompt %q: %w", rel, err)
		}
		n, err := counter.Count(string(raw))
		if err != nil {
			return 0, fmt.Errorf("count shipped prompt %q: %w", rel, err)
		}
		total += n
	}
	return total, nil
}

type pc11RawSurfaceDef struct {
	Floor []string `yaml:"floor"`
}

type pc11RawToolProfile struct {
	Tools map[string]any `yaml:"tools"`
}

func pc11LoadSurfaceFloorTools(surfaceID string) ([]string, error) {
	surfRaw, err := config.Read(config.Rel("packs/painted-wolf/platform/host/coordinator-surfaces.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read coordinator-surfaces.yaml: %w", err)
	}
	var surfaces map[string]pc11RawSurfaceDef
	if err := yaml.Unmarshal(surfRaw, &surfaces); err != nil {
		return nil, fmt.Errorf("decode coordinator-surfaces.yaml: %w", err)
	}
	floorTools := surfaces[surfaceID].Floor
	if len(floorTools) == 0 {
		return nil, fmt.Errorf("coordinator-surfaces.yaml missing %s floor list", surfaceID)
	}
	return floorTools, nil
}

func pc11LoadActiveToolLists() (askTools, buildTools, parkTools, workerTools []string, err error) {
	surfRaw, err := config.Read(config.Rel("packs/painted-wolf/platform/host/coordinator-surfaces.yaml"))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read coordinator-surfaces.yaml: %w", err)
	}
	var surfaces map[string]pc11RawSurfaceDef
	if err := yaml.Unmarshal(surfRaw, &surfaces); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("decode coordinator-surfaces.yaml: %w", err)
	}
	askTools = surfaces["observe_investigate"].Floor
	buildTools = surfaces["implement_investigate"].Floor
	parkTools = surfaces["implement_park"].Floor
	if len(askTools) == 0 || len(buildTools) == 0 || len(parkTools) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("coordinator-surfaces.yaml missing required floor lists (ask=%d build=%d park=%d)",
			len(askTools), len(buildTools), len(parkTools))
	}

	profRaw, err := config.Read(config.Rel("packs/painted-wolf/platform/tools/profiles/explore_readonly.yaml"))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read explore_readonly.yaml: %w", err)
	}
	var prof pc11RawToolProfile
	if err := yaml.Unmarshal(profRaw, &prof); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("decode explore_readonly.yaml: %w", err)
	}
	for name, val := range prof.Tools {
		if s, ok := val.(string); ok && s == "sticky" {
			workerTools = append(workerTools, name)
		}
	}
	sort.Strings(workerTools)
	if len(workerTools) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("explore_readonly.yaml missing sticky worker tools")
	}
	return askTools, buildTools, parkTools, workerTools, nil
}

func host48FirstPrompt(workload string) string {
	switch workload {
	case "review_short":
		return "Inspect pkg/mod001.go through pkg/mod037.go and recover H48Anchor001 via recall."
	case "implementation_long":
		return "Inspect pkg/mod001.go through pkg/mod297.go and recover H48Anchor001 via recall."
	case "restart_mid_session":
		return "Inspect pkg/mod001.go through pkg/mod149.go and checkpoint at call 150."
	case "worker_fanout":
		return "Fan out 3 parallel researcher workers to inspect worker_a.go, worker_b.go, and worker_c.go."
	default:
		return "Inspect repository modules."
	}
}

func host48RestartBoot2CheckpointAndPrompt() (checkpointReply, boot2Prompt string) {
	return "H48 boot1 checkpoint at call 150 persisted.",
		"Continue after restart at call 150, inspect pkg/mod151.go through pkg/mod297.go, and recover H48RestartAnchor001."
}

// pc11ConstrainSessionProfiles applies the host's session posture and mode
// command_effects narrowing (internal/session/profiles/command_effects.go:54-73):
// in Ask mode every profile's CommandEffects is intersected with read_only.
func pc11ConstrainSessionProfiles(profiles []sandbox.ToolProfile, askMode bool) ([]sandbox.ToolProfile, error) {
	out := slices.Clone(profiles)
	if !askMode {
		return out, nil
	}
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		return nil, fmt.Errorf("construct read-only command effects: %w", err)
	}
	for i := range out {
		out[i].CommandEffects &= readOnly
	}
	return out, nil
}

// pc11ProfileByID looks up profileID in the shipped tool profiles.
func pc11ProfileByID(profiles []sandbox.ToolProfile, profileID string) (sandbox.ToolProfile, bool) {
	for _, p := range profiles {
		if p.ID == profileID {
			return p, true
		}
	}
	return sandbox.ToolProfile{}, false
}

// pc11ProjectToolMetas applies host Ask/Build tool clamping and profile-specific
// schema projection (ask_tool_plan.go:42, executor_tool_metadata.go:108-205,
// toolschema/projection.go:96-125, tools.ProjectProviderToolMeta) and returns
// both the ordered provider ToolMetas and the ProjectedSchemas map for
// prompts.TurnProjection (preparation.go:29-52).
func pc11ProjectToolMetas(
	catalog *toolschema.Config,
	profiles []sandbox.ToolProfile,
	profileID string,
	names []string,
	askMode bool,
) ([]tools.ToolMeta, map[string]map[string]any, error) {
	constrained, err := pc11ConstrainSessionProfiles(profiles, askMode)
	if err != nil {
		return nil, nil, err
	}
	prof, ok := pc11ProfileByID(constrained, profileID)
	if !ok {
		return nil, nil, fmt.Errorf("tool profile %q not found in shipped profiles", profileID)
	}
	extExecEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	if err != nil {
		return nil, nil, fmt.Errorf("construct external_exec command effects: %w", err)
	}
	watchConditions := slices.Clone(prof.WatchConditions)
	waitConditions := slices.Clone(prof.WaitConditions)
	// executor_tool_metadata.go:160-166,206-222 (ProfileCanPark / toolVisibleForFilter):
	// checks profile visibility (allowed and not denied) plus wait_conditions
	// (process_done) via toolschema.CanParkCommand.
	profileHasWait := !slices.Contains(prof.DenyTools, "wait") && (prof.Tools["wait"] || prof.StickyTools["wait"] || prof.DeferredTools["wait"])
	hasProgress := !askMode && slices.Contains(names, "update_progress")
	canPark := toolschema.CanParkCommand(profileID, profileHasWait, waitConditions)
	opts := toolschema.ProjectOptions{
		CommandReadOnly:     askMode || !prof.CommandEffects.Allows(extExecEffects),
		CommandHideProgress: !hasProgress,
		AskMode:             askMode,
	}
	var unresolved []string
	metas := make([]tools.ToolMeta, 0, len(names))
	projected := make(map[string]map[string]any, len(names))
	for _, name := range names {
		meta, ok := catalog.ToolMeta(name)
		if !ok {
			unresolved = append(unresolved, name)
			continue
		}
		// worker_tool_plan.go:178-182 & surface/profile.go:370-373: Ask mode clamps
		// to AllowedInAsk and, when no workflow is active, removes both ask_user
		// and update_progress (progress.AuthoringToolID).
		if askMode && (!tools.AllowedInAsk(tools.ToolMeta{Name: meta.Name}) || meta.Name == "ask_user" || meta.Name == progress.AuthoringToolID) {
			continue
		}
		desc := meta.Description
		rawArgs := meta.ArgsSchema
		switch meta.Name {
		case "command":
			// BuildForTestAt never calls SetCommandExternalHidden(true).
			projectedMeta := toolexecution.ProjectCommandMeta(tools.ToolMeta{
				Name:               meta.Name,
				Description:        meta.Description,
				DescriptionEffects: meta.DescriptionEffects,
				ArgsSchema:         meta.ArgsSchema,
			}, prof.CommandEffects, false)
			desc = projectedMeta.Description
			rawArgs = projectedMeta.ArgsSchema
			if !canPark {
				rawArgs = toolschema.PruneCommandParkSchema(rawArgs)
			}
		case "wait":
			if len(waitConditions) > 0 {
				rawArgs = toolschema.NarrowToolSchema("wait", rawArgs, toolschema.ProjectOptions{
					PruneWaitConditions: true,
					WaitConditions:      waitConditions,
				})
			}
		case "watch":
			if len(watchConditions) > 0 {
				rawArgs = toolschema.PruneWaitConditionSchema(rawArgs, watchConditions)
			} else {
				rawArgs = jsonvalue.CloneMap(rawArgs)
			}
			// executor_tool_metadata.go:181-187 (pruneWatchSchema): non-coordinator
			// profiles restrict watch delivery to ["collect"] and omit standing.
			if profileID != prompts.CoordinatorProfileID {
				if properties, ok := rawArgs["properties"].(map[string]any); ok {
					if delivery, ok := properties["delivery"].(map[string]any); ok {
						delivery["enum"] = []any{"collect"}
					}
					delete(properties, "standing")
				}
			}
		case "watch_control":
			// executor_tool_metadata.go:194-205 (pruneWatchControlSchema): deep-clone
			// before mutating so catalog.ToolMeta's map is never aliased or mutated.
			if profileID != prompts.CoordinatorProfileID {
				rawArgs = jsonvalue.CloneMap(rawArgs)
				if properties, ok := rawArgs["properties"].(map[string]any); ok {
					if delivery, ok := properties["delivery"].(map[string]any); ok {
						delivery["enum"] = []any{"collect"}
					}
				}
			}
		}
		projArgs := toolschema.ProjectToolArgsSchema(meta.Name, rawArgs, opts)
		provMeta := tools.ProjectProviderToolMeta(tools.ToolMeta{
			Name:        meta.Name,
			Description: desc,
			ArgsSchema:  projArgs,
		})
		metas = append(metas, provMeta)
		if provMeta.ArgsSchema != nil {
			projected[provMeta.Name] = provMeta.ArgsSchema
		}
	}
	if len(unresolved) > 0 {
		return nil, nil, fmt.Errorf("unresolved tool schema(s) in bundled catalog: %v", unresolved)
	}
	return metas, projected, nil
}

// pc11CountProjectedToolSchemas applies host Ask/Build tool clamping for the
// coordinator profile and returns wire, fit, and OpenAI wrapper counts.
func pc11CountProjectedToolSchemas(
	catalog *toolschema.Config,
	counter promptcachesim.UnitCounter,
	names []string,
	askMode bool,
) (wireTokens, fitTokens, oaiDelta int, err error) {
	return pc11CountProjectedToolSchemasForProfile(catalog, counter, prompts.CoordinatorProfileID, names, askMode)
}

func pc11CountProjectedToolSchemasForProfile(
	catalog *toolschema.Config,
	counter promptcachesim.UnitCounter,
	profileID string,
	names []string,
	askMode bool,
) (wireTokens, fitTokens, oaiDelta int, err error) {
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("load tool profiles: %w", err)
	}
	metas, _, err := pc11ProjectToolMetas(catalog, toolProfiles, profileID, names, askMode)
	if err != nil {
		return 0, 0, 0, err
	}
	type anthropicToolWire struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		InputSchema map[string]any `json:"input_schema,omitempty"`
	}
	type openAIToolFnWire struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Parameters  map[string]any `json:"parameters,omitempty"`
	}
	type openAIToolWire struct {
		Type     string           `json:"type"`
		Function openAIToolFnWire `json:"function"`
	}
	for _, provMeta := range metas {
		// wire_anthropic.go:68-72: exact struct field order (name, description, input_schema).
		raw, mErr := json.Marshal(anthropicToolWire{
			Name:        provMeta.Name,
			Description: provMeta.Description,
			InputSchema: provMeta.ArgsSchema,
		})
		if mErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal projected tool schema %q: %w", provMeta.Name, mErr)
		}
		nWire, cErr := counter.Count(string(raw))
		if cErr != nil {
			return 0, 0, 0, fmt.Errorf("count projected tool schema %q: %w", provMeta.Name, cErr)
		}
		wireTokens += nWire

		// modelcall/request_budget.go:61-65: name + description + 16 + marshaled args.
		argsBytes, aErr := json.Marshal(provMeta.ArgsSchema)
		if aErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal projected args schema %q: %w", provMeta.Name, aErr)
		}
		fitTokens += tokenest.EstimateDefault(provMeta.Name) + tokenest.EstimateDefault(provMeta.Description) + 16 + tokenest.EstimateDefault(string(argsBytes))

		// wire_openai.go:88: exact struct field order (type, function.{name,description,parameters}).
		wrapped, wErr := json.Marshal(openAIToolWire{
			Type: "function",
			Function: openAIToolFnWire{
				Name:        provMeta.Name,
				Description: provMeta.Description,
				Parameters:  provMeta.ArgsSchema,
			},
		})
		if wErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal openai tool schema %q: %w", provMeta.Name, wErr)
		}
		nWrap, wrapErr := counter.Count(string(wrapped))
		if wrapErr != nil {
			return 0, 0, 0, fmt.Errorf("count openai tool schema %q: %w", provMeta.Name, wrapErr)
		}
		if nWrap > nWire {
			oaiDelta += nWrap - nWire
		}
	}
	return wireTokens, fitTokens, oaiDelta, nil
}

var (
	pc11RecallReachOnce sync.Once
	pc11RecallReachVal  toolreach.Request
	pc11RecallReachErr  error
)

// pc11RecallToolReach returns a cached toolreach.Request for the offered recall
// tool carrying its projected bundled schema so guidance templates enable
// can_recall_query, can_recall_history, and can_recall_history_record
// (compaction_summary.go:141-145, compaction/continuation-record.md:23,30).
func pc11RecallToolReach() (toolreach.Request, error) {
	pc11RecallReachOnce.Do(func() {
		catalog, err := toolschema.LoadBundled()
		if err != nil {
			pc11RecallReachErr = fmt.Errorf("load bundled tool schemas for recall reach: %w", err)
			return
		}
		meta, ok := catalog.ToolMeta("recall")
		if !ok {
			pc11RecallReachErr = fmt.Errorf("bundled tool catalog missing recall schema")
			return
		}
		proj := toolschema.ProjectToolArgsSchema("recall", meta.ArgsSchema, toolschema.ProjectOptions{})
		pc11RecallReachVal = toolreach.Offered([]string{"recall"}).WithSchemas(map[string]map[string]any{"recall": proj})
	})
	return pc11RecallReachVal, pc11RecallReachErr
}

// pc11RenderScriptedCompactionReplacement independently renders the 2-row
// compaction replacement (checkpoint bridge + compaction.RenderContinuation,
// compactor.go:142-175,212-214, session_reduction.go:54-64,143-173,
// continuation_render.go:15-23) strictly from the actual dropped scripted turns
// and any prior continuation — zero fabricated summary prose or truncated counts.
func pc11RenderScriptedCompactionReplacement(
	windowTokens int,
	prior *messageview.Continuation,
	dropped []pc11HistTurn,
	counter promptcachesim.UnitCounter,
) (next *messageview.Continuation, bindingTok, fitBindingTok, wireTok int, err error) {
	const checkpointBridge = "Prior conversation compacted. Continuation context follows."
	record := &messageview.Continuation{
		Format: messageview.ContinuationFormat,
		Window: windowTokens,
		Reason: "summarized",
	}
	if prior != nil {
		record.ThroughOrd = prior.ThroughOrd
		record.RemovedRows = prior.RemovedRows
		record.RecordedRows = prior.RecordedRows
		record.SummaryThroughOrd = prior.SummaryThroughOrd
		record.Sources = append(record.Sources, prior.Sources...)
	}
	for _, t := range dropped {
		if t.isSummary {
			continue
		}
		hiOrd := int64(t.startOrd + max(1, t.rows) - 1)
		if hiOrd > record.ThroughOrd {
			record.ThroughOrd = hiOrd
		}
		record.RemovedRows += t.rows
		if t.readIdx > 0 {
			modNum := t.modIdx
			if modNum <= 0 {
				modNum = t.readIdx
			}
			// summary_pages.go:141-157 emits one ContinuationSource per canonical
			// removed row: assistant tool_call row (Tool="command", no handles)
			// followed by tool result row (Tool="command", Handles + Execution).
			asstOrd := int64(t.startOrd)
			if asstOrd > 0 && asstOrd < hiOrd {
				record.Sources = append(record.Sources, messageview.ContinuationSource{
					MessageID:   fmt.Sprintf("00000000-0000-4000-8000-%012d", asstOrd),
					Ord:         asstOrd,
					Tool:        "command",
					Disposition: "reference",
					Tokens:      tokenest.EstimateDefault("command") + tokenest.EstimateDefault(fmt.Sprintf(`{"command":"cat pkg/mod%03d.go"}`, modNum)),
				})
			}
			exitZero := 0
			src := messageview.ContinuationSource{
				MessageID:   fmt.Sprintf("00000000-0000-4000-8000-%012d", hiOrd),
				Ord:         hiOrd,
				Command:     fmt.Sprintf("cat pkg/mod%03d.go", modNum),
				Tool:        "command",
				Handles:     []string{fmt.Sprintf("read#%d", t.readIdx), fmt.Sprintf("command#%d", t.readIdx)},
				Disposition: "reference",
				Tokens:      t.driverTokens(),
				Execution: &messageview.ContinuationExecution{
					CallID:        pc11HostToolCallID(t.readIdx),
					Outcome:       string(api.ToolResultOutcomeCompleted),
					Status:        string(api.InvocationStatusCompleted),
					Invoked:       true,
					SourceVerdict: api.SourceVerdictPassed,
					ProgramState:  "completed",
					ExitCode:      &exitZero,
				},
			}
			record.Sources = append(record.Sources, src)
			if prior == nil || hiOrd > prior.ThroughOrd {
				record.RecordedRows++
			}
		}
	}
	if record.SummaryThroughOrd < record.ThroughOrd {
		record.Reason = "references_only"
	}
	// Background compaction is triggered via ScheduleChunks from
	// internal/session/promptsource/tools.go:108 and
	// internal/session/turnexecution/run.go:320 (both passing turn ctx without
	// toolreach.WithRequest) -> compaction.go:294 -> history/runner.go:50
	// (context.WithoutCancel preserves that bare ctx) -> session_reduction.go:58,
	// so persisted view canonical EstimateMessagesTokens (compaction.go:76,116)
	// measures the schema-less render. By contrast, request_fit.go:45 attaches
	// toolreach.WithRequest(ctx, requestReachFromCompletionRequest(req)) before
	// foreground ApplyView (projection.go:271-278), which re-renders
	// view.Continuation with projected recall schemas (pc11RecallToolReach) for
	// request_fit, turn_request, and wire billing.
	renderedBg, err := compaction.RenderContinuation(context.Background(), record, true, 0)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("render scripted background continuation: %w", err)
	}
	bindingTok = tokenest.EstimateDefault(checkpointBridge) + tokenest.EstimateDefault(renderedBg)
	recallReach, err := pc11RecallToolReach()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	renderCtx := toolreach.WithRequest(context.Background(), recallReach)
	rendered, err := compaction.RenderContinuation(renderCtx, record, true, 0)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("render scripted foreground continuation: %w", err)
	}
	// ApplyView (request_fit.go:78, projection.go:271-278) runs after
	// assembly/engine.go:352 (transcript.ProjectFor), so foreground request_fit
	// and turn_request.go:184 see unprojected checkpointBridge + rendered
	// continuation (fitBindingTok). Right before wire send, internal/llm/registry.go:451
	// runs transcript.Project(req.Messages), which projects ckptMsg and summaryMsg
	// for provider wire serialization and fixture usage accounting (wireTok).
	fitBindingTok = tokenest.EstimateDefault(checkpointBridge) + tokenest.EstimateDefault(rendered)
	ckptMsg := api.Message{
		ID:        "00000000-0000-4000-8000-000000000901",
		Role:      api.MessageRoleUser,
		Content:   checkpointBridge,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
		ContentParts: []api.MessageContentPart{{
			Content:   checkpointBridge,
			Origin:    api.MessageOriginHost,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierTrusted,
			Source:    "compaction",
		}},
		CompactionCheckpoint: true,
	}
	summaryMsg := api.Message{
		ID:        "00000000-0000-4000-8000-000000000902",
		Role:      api.MessageRoleAssistant,
		Content:   rendered,
		Origin:    api.MessageOriginModel,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierUntrusted,
		ContentParts: []api.MessageContentPart{{
			Content:   rendered,
			Origin:    api.MessageOriginModel,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Source:    messageview.CompactionSummarySource,
		}},
	}
	projected := transcript.Project([]api.Message{ckptMsg, summaryMsg})
	var projCkpt, projCont string
	ckptCount, contCount := 0, 0
	ckptIdx, contIdx := -1, -1
	for i, m := range projected {
		switch m.ID {
		case ckptMsg.ID:
			ckptCount++
			ckptIdx = i
			projCkpt = m.Content
		case summaryMsg.ID:
			contCount++
			contIdx = i
			projCont = m.Content
		}
	}
	if ckptCount != 1 || contCount != 1 || ckptIdx < 0 || contIdx <= ckptIdx ||
		strings.TrimSpace(projCkpt) == "" || strings.TrimSpace(projCont) == "" {
		return nil, 0, 0, 0, fmt.Errorf("transcript.Project continuation replacement invalid (ckptCount=%d idx=%d len=%d, contCount=%d idx=%d len=%d)",
			ckptCount, ckptIdx, len(projCkpt), contCount, contIdx, len(projCont))
	}
	wCkpt, err := counter.Count(projCkpt)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	wCont, err := counter.Count(projCont)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	return record, bindingTok, fitBindingTok, wCkpt + wCont, nil
}

// pc11DisjointOmissionIntervals computes the disjoint omitted canonical ordinal
// intervals created when foreground fit drops turns [0..heldFitStart) around
// pinned user-intent rows (request_fit.go:338-341,457-514). For example, on
// implementation_long with leading chrome rows (ord 1-2) and pinned opener
// (ord 3), dropping turns starting at ord 4..15 produces two disjoint intervals:
// [1, 2] and [4, 15].
func pc11DisjointOmissionIntervals(leadingChromeRows int, canonical []pc11HistTurn, heldFitStart int) [][2]int64 {
	if heldFitStart <= 0 || len(canonical) == 0 {
		return nil
	}
	end := min(heldFitStart, len(canonical))
	var intervals [][2]int64
	if leadingChromeRows > 0 {
		intervals = append(intervals, [2]int64{1, int64(leadingChromeRows)})
	}
	var curFrom, curThrough int64
	for i := 0; i < end; i++ {
		t := canonical[i]
		if t.isSummary || t.isProtectedIntent || t.startOrd <= 0 || t.rows <= 0 {
			if curFrom > 0 {
				intervals = append(intervals, [2]int64{curFrom, curThrough})
				curFrom, curThrough = 0, 0
			}
			continue
		}
		lo := int64(t.startOrd)
		hi := int64(t.startOrd + t.rows - 1)
		if curFrom == 0 {
			curFrom, curThrough = lo, hi
		} else if lo == curThrough+1 {
			curThrough = hi
		} else {
			intervals = append(intervals, [2]int64{curFrom, curThrough})
			curFrom, curThrough = lo, hi
		}
	}
	if curFrom > 0 {
		intervals = append(intervals, [2]int64{curFrom, curThrough})
	}
	return intervals
}

// pc11RenderOmissionNotice renders one foreground omission notice for [from, through]
// using the exact omission_notice.go:246-248 guidance template and recall reach.
func pc11RenderOmissionNotice(from, through int64) (string, error) {
	reach, err := pc11RecallToolReach()
	if err != nil {
		return "", err
	}
	text, rErr := guidance.RenderGuidanceWithReach(
		context.Background(),
		reach,
		guidance.CompactionContinuationRecordRef,
		map[string]any{
			"level":               "references",
			"through_ord":         through,
			"omitted_from_ord":    from,
			"omitted_through_ord": through,
		},
	)
	if rErr != nil {
		return "", fmt.Errorf("render omission notice [%d..%d]: %w", from, through, rErr)
	}
	return text, nil
}

// pc11MeasureOmissionNotices renders and counts disjoint foreground omission
// notices using the exact omission_notice.go:246-248 guidance template.
func pc11MeasureOmissionNotices(intervals [][2]int64, counter promptcachesim.UnitCounter) (bindingTok, wireTok int, err error) {
	if len(intervals) == 0 {
		return 0, 0, nil
	}
	for _, iv := range intervals {
		text, rErr := pc11RenderOmissionNotice(iv[0], iv[1])
		if rErr != nil {
			return 0, 0, rErr
		}
		bindingTok += tokenest.EstimateDefault(text)
		n, cErr := counter.Count(text)
		if cErr != nil {
			return 0, 0, cErr
		}
		wireTok += n
	}
	return bindingTok, wireTok, nil
}

type pc11ScriptedOccurrenceSizes struct {
	firstUserPrompt            int
	firstUserPromptBinding     int // canonical EstimateMessagesTokens (no pre-history AGENTS.md)
	firstUserPromptBytes       int // len(firstPrompt) for estimateSingleMessageBytes
	requestToolsTask           int
	requestToolsTaskBytes      int
	fanoutDispatch3            int
	fanoutDispatch3Bytes       int
	fanoutWaitWake             int
	fanoutWaitWakeBytes        int
	fanoutUpdateProgress       int
	fanoutUpdateProgressBytes  int
	updateProgress             int
	updateProgressBytes        int
	catModFirstMin             int // step 2: mod001.go WITH hidden sentinel
	catModFirstCap             int
	catModFirstBinding         int // canonical EstimateMessagesTokens (unprojected, compaction.go:76)
	catModFirstFitBinding      int // projected EstimateMessagesTokens (assembly/engine.go:352 -> request_fit.go:103)
	catModTurnMin              int // step >= 3: mod002.go+ WITHOUT hidden sentinel
	catModTurnCap              int // 1-digit command#2..9
	catModTurnBinding          int // canonical EstimateMessagesTokens (unprojected, compaction.go:76)
	catModTurnFitBinding       int // projected EstimateMessagesTokens (assembly/engine.go:352 -> request_fit.go:103)
	catModTurnCap2             int // 2-digit command#10..99
	catModTurnBinding2         int
	catModTurnFitBinding2      int
	catModTurnCap3             int // 3-digit command#100..297
	catModTurnBinding3         int
	catModTurnFitBinding3      int
	openaiToolCallDelta        int // command read tool_call JSON framing delta vs Anthropic tool_use
	openaiRequestToolsDelta    int // request_tools tool_call JSON framing delta
	openaiFanoutDispatch3Delta int // sum of 3 parallel task tool_call JSON framing deltas
	openaiWaitDelta            int // wait tool_call JSON framing delta
	openaiFanoutUpdProgDelta   int // worker_fanout update_progress(acknowledge_results) tool_call JSON framing delta
	openaiUpdateProgressDelta  int // update_progress tool_call JSON framing delta
	openaiWriteImplDelta       int // write command tool_call JSON framing delta
	openaiRecallIndexDelta     int // recall index tool_call JSON framing delta
	openaiRecallRecordDelta    int // recall record tool_call JSON framing delta
	writeImplTurn              int
	writeImplBinding           int
	writeImplFitBinding        int
	writeImplBytes             int
	restartBoot2Turn           int
	restartCkptTok             int
	restartCkptBytes           int
	restartBoot2PromptTok      int
	restartBoot2PromptBytes    int
	recallIndexTurn            int
	recallIndexBytes           int
	recallRecordTurn           int
	recallRecordBytes          int
	workerPromptTurn           int
	workerReadTurn             int
}

const (
	// Fixed-width synthetic source metadata matching invocation.SourceRevisionForRoot
	// (UUID:epoch format from repochange.CurrentEpoch) and SHA-256 root digest
	// attached to settled tool receipts.
	pc11SynthSourceRevision   = "00000000-0000-4000-8000-000000000099:1"
	pc11SynthSourceRootDigest = "0000000000000000000000000000000000000000000000000000000000000000"
)

// pc11CommandOutputAddress formats the host session output address and ref
// matching program_transport.go and program_output_test.go across OSes.
// pc11HostToolCallID returns a deterministic host-assigned tool call ID matching
// providerwire.NewToolCallID()'s exact 13-char ("call_" + 8 hex) shape used by
// Anthropic (anthropic.go:328) and OpenAI-compat (openai_compat_wire.go:558)
// adapters independently of provider-local wire IDs (call_h48_NNN / call_rb_NNN).
func pc11HostToolCallID(seq int) string {
	if seq < 0 {
		seq = 0
	}
	return fmt.Sprintf("call_%08x", seq)
}

func pc11CommandOutputAddress(progID, stream string) (ref, outputPath string) {
	return "output:program:" + progID + ":" + stream, "$output/" + progID + "." + stream
}

func pc11CountPair(counter promptcachesim.UnitCounter, a, b string) (int, error) {
	na, err := counter.Count(a)
	if err != nil {
		return 0, err
	}
	nb, err := counter.Count(b)
	if err != nil {
		return 0, err
	}
	return na + nb, nil
}

// pc11CountAnthropicTurn counts one (tool_use, tool_result...) turn using exact
// promptcachesim anthropicBlockText semantics: "name:inputJSON" for tool_use
// and decoded content strings for each tool_result block (no outer JSON keys).
func pc11CountAnthropicTurn(counter promptcachesim.UnitCounter, toolUseText string, resultBlocks ...string) (int, error) {
	total, err := counter.Count(toolUseText)
	if err != nil {
		return 0, err
	}
	for _, blk := range resultBlocks {
		if blk == "" {
			continue
		}
		n, err := counter.Count(blk)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// pc11OpenAIToolCallDelta computes the exact wire_openai.go:183-190 JSON
// tool_call framing delta over Anthropic "name:args" for a specific scripted
// tool invocation (including JSON escaping and per-block counter floor).
func pc11OpenAIToolCallDelta(counter promptcachesim.UnitCounter, hostCallID, toolName, argsJSON string) (int, error) {
	oaiCallJSON, err := json.Marshal(struct {
		Role     string `json:"role"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}{
		Role: "assistant",
		ID:   hostCallID,
		Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: toolName, Arguments: argsJSON},
	})
	if err != nil {
		return 0, err
	}
	oaiTok, err := counter.Count(string(oaiCallJSON))
	if err != nil {
		return 0, err
	}
	anthTok, err := counter.Count(toolName + ":" + argsJSON)
	if err != nil {
		return 0, err
	}
	return max(0, oaiTok-anthTok), nil
}

// pc11ProjectCommandResultBlocks constructs a deterministic bound command
// receipt matching host_48cell_matrix_test.go and projects it through the real
// transcript.ProjectFor (projectCommandResult) path, returning every projected
// tool content block and the underlying raw command JSON (with handle tags).
func pc11ProjectCommandResultBlocks(callID, stdout string) ([]string, string, error) {
	return pc11ProjectCommandResultBlocksWithEffects(callID, "", stdout, 1, 0)
}

// pc11ProjectCommandResultBlocksForRead builds a bound command tool message
// with per-read handles and source-range coverage (program_observation.go:54-78,
// batch_commit.go:58-61: "[read#N <path>:1-<lines>]\n[command#N]\n") and
// projects it through transcript.ProjectFor.
func pc11ProjectCommandResultBlocksForRead(callID, relPath, stdout string, readIdx int) ([]string, string, error) {
	return pc11ProjectCommandResultBlocksWithEffects(callID, relPath, stdout, readIdx, 0)
}

func pc11ProjectCommandResultBlocksWithEffects(callID, relPath, stdout string, readIdx, completedEffects int) ([]string, string, error) {
	if readIdx <= 0 {
		readIdx = 1
	}
	const (
		invID  = "00000000-0000-4000-8000-000000000001"
		progID = "00000000-0000-4000-8000-000000000002"
		msgID  = "00000000-0000-4000-8000-000000000003"
	)
	status := 0
	lineCount := strings.Count(stdout, "\n")
	// Fields match ProgramRuntime.outcome (program_output_delivery.go:105-156):
	// ResultVersion, Outcome, and ReplayAvailable are left at zero values, and
	// staged output streams (StdoutRef / Outputs) are only emitted when stdout != "".
	outcome := command.ProgramOutcome{
		ProgramID:        progID,
		DetailRef:        "output:program-source:" + progID, // program_entry.go:688
		State:            "completed",
		Status:           status,
		Stdout:           stdout,
		Stderr:           "",
		ExecutedChildren: 1,
		CompletedEffects: completedEffects,
	}
	if stdout != "" {
		stdoutRef, stdoutPath := pc11CommandOutputAddress(progID, "stdout")
		outcome.StdoutRef = stdoutRef
		outcome.Outputs = []api.CommandProgramOutputWindow{{
			Stream:            "stdout",
			Ref:               stdoutRef,
			OutputPath:        stdoutPath,
			TotalBytes:        int64(len(stdout)),
			TotalLines:        lineCount,
			Complete:          true,
			Truncated:         false,
			InlineBudgetBytes: 12 << 10,
		}}
	}
	rawBytes, err := literaljson.Marshal(outcome)
	if err != nil {
		return nil, "", fmt.Errorf("marshal bound command result: %w", err)
	}
	rawBody := string(rawBytes)
	cmdHandle := fmt.Sprintf("command#%d", readIdx)
	readHandle := fmt.Sprintf("read#%d", readIdx)
	var handles []string
	if stdout != "" {
		handles = []string{readHandle, cmdHandle}
		rawBody = guidance.PrependHandleTag(rawBody, cmdHandle)
		if relPath != "" && lineCount > 0 {
			rawBody = fmt.Sprintf("[%s %s:1-%d]\n%s", readHandle, relPath, lineCount, rawBody)
		} else {
			rawBody = guidance.PrependHandleTag(rawBody, readHandle)
		}
	} else {
		handles = []string{cmdHandle}
		rawBody = guidance.PrependHandleTag(rawBody, cmdHandle)
	}
	msg := api.Message{
		ID:              msgID,
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         rawBody,
		EvidenceHandles: handles,
		ContentParts: []api.MessageContentPart{{
			Content:   rawBody,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
		}},
		ToolResult: &api.ToolResult{
			ToolCallID: pc11HostToolCallID(readIdx),
			Tool:       "command",
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:            invID,
				Tool:          "command",
				ToolCallID:    pc11HostToolCallID(readIdx),
				Invoked:       true,
				Status:        api.InvocationStatusCompleted,
				SourceVerdict: api.SourceVerdictPassed,
				// Non-verification command calls (program_failure.go:15,
				// program_attend.go:488,501) stamp SourceRun with empty
				// SourceRevision/SourceRootDigest, which batch_interrupted.go:101-103
				// carries onto the settled receipt so tool_feedback_projection.go:92-94
				// omits those empty fields while keeping source_verdict="passed".
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              progID,
				ParentReceiptID: invID,
				State:           "completed",
				StatusCode:      &status,
			},
		},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{msg})
	var toolMsg *api.Message
	for i := range projected {
		if projected[i].Role == api.MessageRoleTool {
			toolMsg = &projected[i]
			break
		}
	}
	if toolMsg == nil || !toolMsg.ModelProjected || toolMsg.Content == "" {
		return nil, "", fmt.Errorf("transcript.ProjectFor produced no projected tool message for command")
	}
	leakedRawReceipt := strings.Contains(toolMsg.Content, `"program_id"`)
	hasStdout := stdout == "" || strings.Contains(toolMsg.Content, strings.TrimSpace(stdout))
	hasInvocation := strings.Contains(toolMsg.Content, invID)
	if toolMsg.Content == rawBody || leakedRawReceipt || !hasStdout || !hasInvocation {
		return nil, "", fmt.Errorf("transcript.ProjectFor structural check failed (raw=%v stdout=%v invocation=%v)",
			leakedRawReceipt, hasStdout, hasInvocation)
	}
	return []string{toolMsg.Content}, rawBody, nil
}

// pc11ProjectGenericToolBlocks projects a non-command tool result (with its
// bound host invocation receipt) through the real transcript.ProjectFor path
// and returns an error if required tool content or invocation projection is missing.
func pc11ProjectGenericToolBlocks(toolName, callID, body string) ([]string, error) {
	return pc11ProjectGenericToolBlocksWithIDs(
		toolName,
		callID,
		"00000000-0000-4000-8000-000000000011",
		"00000000-0000-4000-8000-000000000012",
		body,
		nil,
	)
}

func pc11ProjectGenericToolBlocksWithIDs(toolName, callID, invID, msgID, body string, handles []string) ([]string, error) {
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("empty tool body for %s (%s)", toolName, callID)
	}
	tagged := body
	for i := len(handles) - 1; i >= 0; i-- {
		tagged = guidance.PrependHandleTag(tagged, handles[i])
	}
	msg := api.Message{
		ID:              msgID,
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         tagged,
		EvidenceHandles: handles,
		ContentParts: []api.MessageContentPart{{
			Content:   tagged,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
		}},
		ToolResult: &api.ToolResult{
			ToolCallID: pc11HostToolCallID(1),
			Tool:       toolName,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:               invID,
				Tool:             toolName,
				ToolCallID:       pc11HostToolCallID(1),
				Invoked:          true,
				Status:           api.InvocationStatusCompleted,
				SourceRevision:   pc11SynthSourceRevision,
				SourceRootDigest: pc11SynthSourceRootDigest,
			},
		},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{msg})
	for i := range projected {
		m := &projected[i]
		if m.Role != api.MessageRoleTool {
			continue
		}
		if !m.ModelProjected || m.Content == "" || !strings.Contains(m.Content, body) || !strings.Contains(m.Content, invID) {
			return nil, fmt.Errorf("transcript.ProjectFor structural check failed for %s (%s)", toolName, callID)
		}
		for _, h := range handles {
			if !strings.Contains(m.Content, h) {
				return nil, fmt.Errorf("transcript.ProjectFor missing handle %q for %s (%s)", h, toolName, callID)
			}
		}
		return []string{m.Content}, nil
	}
	return nil, fmt.Errorf("transcript.ProjectFor produced no projected tool message for %s (%s)", toolName, callID)
}

// pc11InstallScopedAnchorRegistry installs the bundled anchor binding registry
// for the duration of t and restores the previous process-wide registry via
// t.Cleanup to avoid process-global leakage across tests.
func pc11InstallScopedAnchorRegistry(t *testing.T) {
	t.Helper()
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	previous := anchor.DefaultRegistry()
	anchor.SetDefaultRegistry(reg)
	root := configlayout.FindModuleRoot()
	if root == "" {
		t.Fatal("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	t.Cleanup(func() {
		guidance.SetGuidanceRenderer(nil)
		anchor.SetDefaultRegistry(previous)
	})
}

// pc11RenderRootAgentsMD renders root workspace AGENTS.md through the real
// governance.BuildScopedInject + prompts.InjectRenderer path with fixed-width
// synthetic UUIDs. Nested docs/AGENTS.md is excluded unless a workload reaches
// docs/ (neither review_short nor implementation_long reads docs/).
func pc11RenderRootAgentsMD() (string, error) {
	const (
		synthSessionID = "00000000-0000-4000-8000-000000000021"
		synthRootID    = "00000000-0000-4000-8000-000000000022"
	)
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	file := governance.ScopedAgentsMD{
		Revision: agentpolicy.Revision{
			RootID: synthRootID,
			Path:   "AGENTS.md",
		},
		Content: strings.Repeat("Review policy rule. ", 200),
	}
	inj, err := governance.BuildScopedInject(context.Background(), renderer, synthSessionID, synthRootID, file)
	if err != nil {
		return "", fmt.Errorf("render root AGENTS.md inject: %w", err)
	}
	if strings.TrimSpace(inj.Content) == "" || !strings.Contains(inj.Content, synthRootID) {
		return "", fmt.Errorf("rendered root AGENTS.md inject missing scope identity")
	}
	return inj.Content, nil
}

// pc11RenderAgentsMDIndex renders the session-start "## Available AGENTS.md files"
// standing pre-history inject (pre_history_injects.go:28, governance.BuildIndexInject)
// for workloads whose fixture writes root AGENTS.md and docs/AGENTS.md
// (host_48cell_matrix_test.go:1025-1027).
func pc11RenderAgentsMDIndex() (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000021"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	inj, err := governance.BuildIndexInject(context.Background(), renderer, synthSessionID, []governance.ResolvedAgentsMD{
		{Path: "AGENTS.md"},
		{Path: "docs/AGENTS.md"},
	})
	if err != nil {
		return "", fmt.Errorf("render AGENTS.md index inject: %w", err)
	}
	if strings.TrimSpace(inj.Content) == "" {
		return "", fmt.Errorf("rendered AGENTS.md index inject returned empty")
	}
	return inj.Content, nil
}

// pc11RenderProgressTurnState renders the dynamic turn-state volatile inject
// (pre_history_injects.go:187,314-335, inject.RenderTurnStateBlock) for a
// SeedProgress checklist in the given state (pending before update_progress,
// done on subsequent turns; suppressed on the update_progress response turn
// itself by progress_receipt.go:14-45).
func pc11RenderProgressTurnState(state string) (string, error) {
	return pc11RenderTurnStateForSurface("implement_investigate", state, nil, nil)
}

func pc11RenderTurnStateForSurface(surfaceID, state string, unaccounted []progress.UnaccountedResult, workers []map[string]any) (string, error) {
	const (
		synthSessionID = "00000000-0000-4000-8000-000000000040"
		synthScopeID   = "00000000-0000-4000-8000-000000000041"
	)
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	if err != nil {
		return "", fmt.Errorf("new prompt reader %s: %w", surfaceID, err)
	}
	snapStr := ""
	if state != "" {
		baseSnap := progress.NewSnapshot("", progress.Row{ID: "p1", State: state, Label: "wiring test plan"})
		if len(unaccounted) > 0 {
			baseSnap.Reconciliation = &progress.Reconciliation{Unaccounted: unaccounted}
		}
		snap := progress.ForRequest(synthScopeID, baseSnap)
		snapJSON, mErr := literaljson.Marshal(snap)
		if mErr != nil {
			return "", fmt.Errorf("marshal progress snapshot (%s): %w", state, mErr)
		}
		snapStr = string(snapJSON)
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block, err := inject.RenderTurnStateBlock(context.Background(), renderer, synthSessionID, inject.TurnStateInjectInput{
		Reader:           reader,
		ProgressSnapshot: snapStr,
		Workers:          workers,
	})
	if err != nil {
		return "", fmt.Errorf("render progress turn state (%s/%s): %w", surfaceID, state, err)
	}
	if strings.TrimSpace(block) == "" {
		return "", fmt.Errorf("rendered progress turn state (%s) returned empty", state)
	}
	// pre_history_injects.go:188-190 emits turn-state with Authority=None, so
	// assembly/engine.go:352 (transcript.ProjectFor) wraps it with "Data from host:\n".
	// Because no AuthoritySystem row is present in this single-message projection,
	// ProjectFor prepends a standalone authority notice (content_provenance.go:178-188);
	// select the projected turn-state row by its unique ID so we exclude that notice
	// (already counted in the standing prompt).
	const synthTurnStateMsgID = "00000000-0000-4000-8000-000000000045"
	proj := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{{
		ID:        synthTurnStateMsgID,
		Role:      api.MessageRoleSystem,
		Content:   block,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}})
	var projectedContent string
	matches := 0
	for _, m := range proj {
		if m.ID == synthTurnStateMsgID {
			matches++
			projectedContent = m.Content
		}
	}
	if matches != 1 || strings.TrimSpace(projectedContent) == "" {
		return "", fmt.Errorf("project progress turn state (%s): matches=%d len=%d", state, matches, len(projectedContent))
	}
	return projectedContent, nil
}

// pc11MeasureFanoutDispatch3 models the three separate task invocations from
// host_48cell_matrix_test.go:1281-1291 using wiring.TaskToolArgs, authentic
// taskEnqueueOutput results (scope_mode="read", [task#N] handle binding), and
// one bound transcript.ProjectFor receipt per invocation with per-block token
// counting and per-result chunk capping.
func pc11MeasureFanoutDispatch3WithOAIDelta(chunkThreshold int, counter promptcachesim.UnitCounter) (total, oaiDelta, bodyBytes int, err error) {
	// Tool call IDs follow providerwire/tool_calls.go:155 ("call_" + 8 hex chars).
	specs := []struct {
		callID, name, goal, handle, invID, msgID string
	}{
		{"call_00000002", "worker-a", "Inspect worker_a.go and report WorkerAnchorA.", "task#1", "00000000-0000-4000-8000-000000000101", "00000000-0000-4000-8000-000000000111"},
		{"call_00000003", "worker-b", "Inspect worker_b.go and report WorkerAnchorB.", "task#2", "00000000-0000-4000-8000-000000000102", "00000000-0000-4000-8000-000000000112"},
		{"call_00000004", "worker-c", "Inspect worker_c.go and report WorkerAnchorC.", "task#3", "00000000-0000-4000-8000-000000000103", "00000000-0000-4000-8000-000000000113"},
	}
	for _, s := range specs {
		args := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, s.goal)
		args["name"] = s.name
		argsJSON, mErr := json.Marshal(args)
		if mErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal task args %s: %w", s.callID, mErr)
		}
		resJSON, mErr := json.Marshal(map[string]any{
			"worker":             s.name,
			"agent_type":         orchestration.ProfileRepoResearcher,
			"status":             "enqueued",
			"scope_mode":         "read",
			"sibling_files_live": false,
			"workspace_kind":     "primary",
		})
		if mErr != nil {
			return 0, 0, 0, fmt.Errorf("marshal task result %s: %w", s.callID, mErr)
		}
		blocks, pErr := pc11ProjectGenericToolBlocksWithIDs("task", s.callID, s.invID, s.msgID, string(resJSON), []string{s.handle})
		if pErr != nil {
			return 0, 0, 0, pErr
		}
		useTok, cErr := counter.Count("task:" + string(argsJSON))
		if cErr != nil {
			return 0, 0, 0, cErr
		}
		resTok, cErr := counter.Count(blocks[0])
		if cErr != nil {
			return 0, 0, 0, cErr
		}
		dOAI, dErr := pc11OpenAIToolCallDelta(counter, s.callID, "task", string(argsJSON))
		if dErr != nil {
			return 0, 0, 0, dErr
		}
		total += useTok + min(chunkThreshold, resTok)
		oaiDelta += dOAI
		bodyBytes += max(1, len(resJSON))
	}
	return total, oaiDelta, bodyBytes, nil
}

func pc11PreviewRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// pc11BuildStoredCommandRecordEnvelope mirrors internal/recall/history_record.go
// (historyRecord SQL json_object) for a stored command tool message, including
// the full api.CommandProgramReceipt populated by program_output_delivery.go.
func pc11BuildStoredCommandRecordEnvelope(msgID, callID, mod001RawJSON string) (string, error) {
	const (
		invID         = "00000000-0000-4000-8000-000000000001"
		progID        = "00000000-0000-4000-8000-000000000002"
		activityID    = "00000000-0000-4000-8000-000000000004"
		asstMsgID     = "00000000-0000-4000-8000-000000000005"
		execID        = "00000000-0000-4000-8000-000000000006"
		stepID        = "00000000-0000-4000-8000-000000000007"
		catalogDigest = "0000000000000000000000000000000000000000000000000000000000000001"
		sourceDigest  = "0000000000000000000000000000000000000000000000000000000000000002"
	)
	status := 0
	startedAt := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	settledAt := startedAt.Add(10 * time.Millisecond)
	stdoutRef, stdoutPath := pc11CommandOutputAddress(progID, "stdout")
	lineCount := strings.Count(mod001RawJSON, "\n")
	// Order and fields mirror internal/recall/history_record.go (tool_result
	// excludes $.content and $.invocation via json_remove).
	env := struct {
		ID                  string          `json:"id"`
		Role                string          `json:"role"`
		Origin              string          `json:"origin"`
		Authority           string          `json:"authority"`
		TrustTier           string          `json:"trust_tier"`
		AuthorPersonID      string          `json:"author_person_id"`
		Kind                string          `json:"kind"`
		HostSecretRedaction any             `json:"host_secret_redaction"`
		ArtifactIDs         any             `json:"artifact_ids"`
		ToolCalls           []any           `json:"tool_calls"`
		ToolResult          *api.ToolResult `json:"tool_result"`
		WorkerSummary       any             `json:"worker_summary"`
		Grounding           any             `json:"grounding"`
		ContentParts        any             `json:"content_parts"`
		Content             string          `json:"content"`
	}{
		ID:        msgID,
		Role:      string(api.MessageRoleTool),
		Origin:    string(api.MessageOriginTool),
		Authority: string(api.ContentAuthorityNone),
		TrustTier: string(api.ContentTrustTierUntrusted),
		Kind:      "chat",
		ToolCalls: []any{},
		ToolResult: &api.ToolResult{
			ToolCallID:         callID,
			AssistantMessageID: asstMsgID,
			Tool:               "command",
			DisplaySubject:     "cat pkg/mod001.go",
			Outcome:            api.ToolResultOutcomeCompleted,
			UiVisibility:       api.ToolResultUiVisibilityNormal,
			ToolArgs:           map[string]any{"command": "cat pkg/mod001.go"},
			CardFacts: []api.ActionFact{{
				Kind:  api.ActionFactSourceObservation,
				Count: 1,
				Noun:  "file",
				Items: []string{"pkg/mod001.go"},
			}},
			CommandProgram: &api.CommandProgramReceipt{
				ID:               progID,
				ParentReceiptID:  invID,
				LanguageVersion:  1,
				CatalogDigest:    catalogDigest,
				SourceDigest:     sourceDigest,
				SourceRef:        "program_source:" + progID,
				State:            "completed",
				StatusCode:       &status,
				DetailRef:        "program_receipt:" + progID,
				ProgressState:    "completed",
				StartedAt:        startedAt,
				SettledAt:        &settledAt,
				ActivityRevision: 1,
				Activities: []api.CommandActivity{{
					ID:             activityID,
					Group:          "inspect",
					Phase:          "read",
					Label:          "cat",
					Subject:        "pkg/mod001.go",
					Outcome:        "completed",
					State:          "completed",
					StatusCode:     &status,
					Repetitions:    1,
					ExecutionCount: 1,
					ExecutionIDs:   []string{execID},
					Spans: []api.CommandActivitySpan{{
						SourceRef: "program_source:" + progID,
						StartByte: 0,
						EndByte:   len("cat pkg/mod001.go"),
					}},
					Steps: []api.CommandActivityStep{{
						ID:      stepID,
						Command: "cat",
						Count:   1,
						State:   "completed",
						Outcome: "completed",
					}},
				}},
				Outputs: []api.CommandProgramOutputWindow{{
					Stream:            "stdout",
					Ref:               stdoutRef,
					OutputPath:        stdoutPath,
					TotalBytes:        int64(len(mod001RawJSON)),
					TotalLines:        lineCount,
					Complete:          true,
					Truncated:         false,
					HeadEndByte:       int64(len(mod001RawJSON)),
					HeadEndLine:       lineCount,
					InlineBudgetBytes: 12 << 10,
				}},
			},
		},
		Content: mod001RawJSON,
	}
	raw, err := literaljson.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("marshal stored command record envelope: %w", err)
	}
	return string(raw), nil
}

// pc11ProjectRecallBlocks projects a typed recall.Result through the real
// transcript.ProjectFor (projectSourceText -> projectRecallText) path and
// structurally verifies handles, selected record coordinates, recorded source
// separation, matching tool identity, and tool_feedback invocation binding.
func pc11ProjectRecallBlocks(
	callID, invID, msgID, recallHandle string,
	expectedHandles []string,
	res recall.Result,
	expectRecorded bool,
	expectedSource string,
	expectedToolName string,
) ([]string, string, error) {
	raw, err := literaljson.Marshal(res)
	if err != nil {
		return nil, "", fmt.Errorf("marshal recall result (%s): %w", callID, err)
	}
	body := string(raw)
	var msgHandles []string
	if recallHandle != "" {
		body = guidance.PrependHandleTag(body, recallHandle)
		msgHandles = []string{recallHandle}
	}
	msg := api.Message{
		ID:              msgID,
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         body,
		EvidenceHandles: msgHandles,
		ContentParts: []api.MessageContentPart{{
			Content:   body,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
		}},
		ToolResult: &api.ToolResult{
			ToolCallID: pc11HostToolCallID(2),
			Tool:       recall.ToolName,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:               invID,
				Tool:             recall.ToolName,
				ToolCallID:       pc11HostToolCallID(2),
				Invoked:          true,
				Status:           api.InvocationStatusCompleted,
				SourceRevision:   pc11SynthSourceRevision,
				SourceRootDigest: pc11SynthSourceRootDigest,
			},
		},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{msg})
	for i := range projected {
		m := &projected[i]
		if m.Role != api.MessageRoleTool {
			continue
		}
		if !m.ModelProjected || m.Content == "" || !strings.Contains(m.Content, invID) {
			return nil, "", fmt.Errorf("transcript.ProjectFor recall projection missing invocation (%s)", callID)
		}
		for _, h := range expectedHandles {
			if !strings.Contains(m.Content, h) {
				return nil, "", fmt.Errorf("transcript.ProjectFor recall projection missing handle %q (%s)", h, callID)
			}
		}
		if expectRecorded {
			wantTool := fmt.Sprintf(`"tool":%q`, expectedToolName)
			if !strings.Contains(m.Content, `"body_part":1`) || expectedSource == "" ||
				!strings.Contains(m.Content, expectedSource) || !strings.Contains(m.Content, wantTool) {
				return nil, "", fmt.Errorf("transcript.ProjectFor recall record did not separate recall_metadata and recorded source (%s)", callID)
			}
		} else if !strings.Contains(m.Content, `"record_request"`) {
			return nil, "", fmt.Errorf("transcript.ProjectFor recall index missing record_request (%s)", callID)
		}
		return []string{m.Content}, body, nil
	}
	return nil, "", fmt.Errorf("transcript.ProjectFor produced no projected recall message (%s)", callID)
}

// pc11VerifyRecallIndexFixtureOrder verifies that scripted recall index matches
// carry the exact role sequence and strictly monotonic Ord/Seq coordinates
// implied by the workload fixture before pricing.
func pc11VerifyRecallIndexFixtureOrder(workload string, entries []recall.HistoryEntry) error {
	var wantRoles []string
	switch workload {
	case "restart_mid_session":
		wantRoles = []string{"tool", "user", "assistant"}
	case "review_short", "implementation_long":
		wantRoles = []string{"user", "tool", "assistant"}
	default:
		wantRoles = []string{"tool", "assistant"}
	}
	if len(entries) != len(wantRoles) {
		return fmt.Errorf("recall index for %s produced %d entries, want %d (%v)", workload, len(entries), len(wantRoles), wantRoles)
	}
	for i, e := range entries {
		if e.Role != wantRoles[i] {
			return fmt.Errorf("recall index for %s entry %d role = %q, want %q", workload, i, e.Role, wantRoles[i])
		}
		if e.Record == nil || e.Record.MessageID != e.MessageID || e.Record.SourceSeq != e.Seq {
			return fmt.Errorf("recall index for %s entry %d record_request mismatch", workload, i)
		}
		if i > 0 && (e.Ord <= entries[i-1].Ord || e.Seq <= entries[i-1].Seq) {
			return fmt.Errorf("recall index for %s entry %d non-monotonic coordinates (%d/%d <= %d/%d)",
				workload, i, e.Ord, e.Seq, entries[i-1].Ord, entries[i-1].Seq)
		}
	}
	return nil
}

// pc11MeasureRecallIndexTurn models step 1 of two-step recall
// (host_48cell_matrix_test.go:976-986): both user prompts (opener and restart
// Boot 2 prompt) are gated by scripted anchorQuery match, coordinates (Ord/Seq)
// derive monotonically from the workload's scripted turn counts, and role/order
// invariants are verified against the fixture before pricing.
func pc11MeasureRecallIndexTurn(
	workload, anchorQuery, firstPrompt, mod001RawJSON, userMsgID, toolMsgID, asstMsgID string,
	mod001Handles []string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (int, int, recall.Result, error) {
	const (
		idxInvID    = "00000000-0000-4000-8000-000000000211"
		idxResMsgID = "00000000-0000-4000-8000-000000000212"
		boot2MsgID  = "00000000-0000-4000-8000-000000000204"
	)
	totalCoord := 40
	if wSpec, ok := independentReplayWorkloadSpec(workload); ok && wSpec.coordCalls > 0 {
		totalCoord = wSpec.coordCalls
	}
	const (
		openerOrd int64 = 1
		toolOrd   int64 = 3
		boot2Ord  int64 = 301 // 1 opener + 149*2 tool turns + 1 checkpoint reply + 1 boot2 prompt
	)
	asstOrd := int64(1 + (totalCoord-2)*2 + 1)
	if workload == "restart_mid_session" && asstOrd <= boot2Ord {
		asstOrd = boot2Ord + 2
	}

	idxArgsJSON, err := json.Marshal(map[string]any{
		"history": map[string]any{"search": anchorQuery, "through_ord": 900},
	})
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	asstPreviewSrc := fmt.Sprintf(`[{"id":"call_h48_rec_idx","name":"recall","arguments":%q}]`, string(idxArgsJSON))

	idxEntries := make([]recall.HistoryEntry, 0, 3)
	if strings.Contains(firstPrompt, anchorQuery) {
		idxEntries = append(idxEntries, recall.HistoryEntry{
			MessageID: userMsgID, Ord: openerOrd, Role: "user",
			Content: pc11PreviewRunes(firstPrompt, 120), Runes: utf8.RuneCountInString(firstPrompt), Seq: openerOrd,
			Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: userMsgID, SourceSeq: openerOrd},
		})
	}
	if strings.Contains(mod001RawJSON, anchorQuery) {
		idxEntries = append(idxEntries, recall.HistoryEntry{
			MessageID: toolMsgID, Ord: toolOrd, Role: "tool", Handles: mod001Handles,
			Content: pc11PreviewRunes(mod001RawJSON, 120), Runes: utf8.RuneCountInString(mod001RawJSON), Seq: toolOrd,
			Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: toolMsgID, SourceSeq: toolOrd},
		})
	}
	if workload == "restart_mid_session" {
		_, boot2Prompt := host48RestartBoot2CheckpointAndPrompt()
		if strings.Contains(boot2Prompt, anchorQuery) {
			idxEntries = append(idxEntries, recall.HistoryEntry{
				MessageID: boot2MsgID, Ord: boot2Ord, Role: "user",
				Content: pc11PreviewRunes(boot2Prompt, 120), Runes: utf8.RuneCountInString(boot2Prompt), Seq: boot2Ord,
				Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: boot2MsgID, SourceSeq: boot2Ord},
			})
		}
	}
	if strings.Contains(asstPreviewSrc, anchorQuery) {
		idxEntries = append(idxEntries, recall.HistoryEntry{
			MessageID: asstMsgID, Ord: asstOrd, Role: "assistant",
			Content: pc11PreviewRunes(asstPreviewSrc, 120), Runes: utf8.RuneCountInString(asstPreviewSrc), Seq: asstOrd,
			Record: &recall.HistoryRequest{Format: "record", ThroughOrd: 900, MessageID: asstMsgID, SourceSeq: asstOrd},
		})
	}
	if err := pc11VerifyRecallIndexFixtureOrder(workload, idxEntries); err != nil {
		return 0, 0, recall.Result{}, err
	}
	idxBytes := 0
	for _, e := range idxEntries {
		idxBytes += len(e.Content)
	}
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, 0, recall.Result{}, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	nextAction, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}).
		RenderGuidance(context.Background(), "recall/record-request", map[string]any{"can_recall_history": true})
	if err != nil {
		return 0, 0, recall.Result{}, fmt.Errorf("render recall/record-request guidance: %w", err)
	}
	idxRes := recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "this session only",
		Count:       recall.Count{Value: len(idxEntries), Relation: recall.RelationExact},
		History:     &recall.HistoryPage{Format: "index", Entries: idxEntries, ThroughOrd: 900, Recorded: true},
		NextAction:  strings.TrimSpace(nextAction),
		Receipt:     recall.Receipt{Tool: recall.ToolName, PathsTouched: len(idxEntries), BytesReturned: idxBytes},
	}
	idxBlocks, idxRawBody, err := pc11ProjectRecallBlocks("call_h48_rec_idx", idxInvID, idxResMsgID, "recall#1", mod001Handles, idxRes, false, "", "")
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	idxUseTok, err := counter.Count("recall:" + string(idxArgsJSON))
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	idxResTok, err := counter.Count(idxBlocks[0])
	if err != nil {
		return 0, 0, recall.Result{}, err
	}
	return idxUseTok + min(chunkThreshold, idxResTok), max(1, len(idxRawBody)), idxRes, nil
}

// pc11MeasureRecallRecordTurn models step 2 of two-step recall
// (host_48cell_matrix_test.go:987-1008): selects the tool entry's typed
// record_request (UUID + source_seq) from the index result and reads the stored
// tool message envelope through transcript.ProjectFor (projectRecallText).
func pc11MeasureRecallRecordTurn(
	idxRes recall.Result,
	mod001RawJSON string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (int, int, error) {
	const (
		bodyInvID    = "00000000-0000-4000-8000-000000000221"
		bodyResMsgID = "00000000-0000-4000-8000-000000000222"
	)
	if idxRes.History == nil {
		return 0, 0, fmt.Errorf("recall index result missing history page")
	}
	var selected *recall.HistoryEntry
	for i := range idxRes.History.Entries {
		e := &idxRes.History.Entries[i]
		if e.Role == "tool" && e.Record != nil {
			selected = e
			break
		}
	}
	if selected == nil || selected.Record.MessageID == "" || selected.Record.SourceSeq <= 0 {
		return 0, 0, fmt.Errorf("recall index result missing tool record_request")
	}
	storedEnvelope, err := pc11BuildStoredCommandRecordEnvelope(selected.Record.MessageID, "call_h48_001", mod001RawJSON)
	if err != nil {
		return 0, 0, err
	}
	const bodyRunes = 4096
	totalRunes := utf8.RuneCountInString(storedEnvelope)
	pageContent := pc11PreviewRunes(storedEnvelope, bodyRunes)
	var nextOffset *int
	var nextReq *recall.HistoryContinuation
	if utf8.RuneCountInString(pageContent) < totalRunes {
		n := utf8.RuneCountInString(pageContent)
		nextOffset = &n
		nextReq = &recall.HistoryContinuation{
			History: recall.HistoryRequest{
				Format:     "record",
				BodyRunes:  bodyRunes,
				ThroughOrd: selected.Record.ThroughOrd,
				MessageID:  selected.Record.MessageID,
				SourceSeq:  selected.Record.SourceSeq,
				Offset:     n,
			},
		}
	}
	bodyArgsJSON, err := json.Marshal(map[string]any{
		"history": map[string]any{
			"body_runes":  bodyRunes,
			"format":      selected.Record.Format,
			"message_id":  selected.Record.MessageID,
			"source_seq":  selected.Record.SourceSeq,
			"through_ord": selected.Record.ThroughOrd,
		},
	})
	if err != nil {
		return 0, 0, err
	}
	bodyRes := recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "this session only",
		Count:       recall.Count{Value: 1, Relation: recall.RelationExact},
		Truncated:   nextOffset != nil,
		NextRequest: nextReq,
		History: &recall.HistoryPage{
			Format: "record",
			Entries: []recall.HistoryEntry{{
				MessageID: selected.Record.MessageID,
				Ord:       selected.Ord,
				Role:      selected.Role,
				Handles:   selected.Handles,
				Content:   pageContent,
				Runes:     totalRunes,
				Seq:       selected.Record.SourceSeq,
			}},
			NextOffset: nextOffset,
			ThroughOrd: selected.Record.ThroughOrd,
			Recorded:   true,
		},
		Receipt: recall.Receipt{Tool: recall.ToolName, PathsTouched: 1, BytesReturned: len(pageContent), Truncated: nextOffset != nil},
	}
	if bodyRes.Truncated {
		bodyRes.Count.Relation = recall.RelationAtLeast
		root := configlayout.FindModuleRoot()
		if root == "" {
			return 0, 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
		}
		contAction, contErr := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}).
			RenderGuidance(context.Background(), "recall/history-continuation", map[string]any{"can_recall_history": true})
		if contErr != nil {
			return 0, 0, fmt.Errorf("render recall/history-continuation guidance: %w", contErr)
		}
		bodyRes.NextAction = strings.TrimSpace(contAction)
	}
	bodyBlocks, bodyRawBody, err := pc11ProjectRecallBlocks("call_h48_rec_body", bodyInvID, bodyResMsgID, "recall#2", selected.Handles, bodyRes, true, pageContent, "command")
	if err != nil {
		return 0, 0, err
	}
	bodyUseTok, err := counter.Count("recall:" + string(bodyArgsJSON))
	if err != nil {
		return 0, 0, err
	}
	bodyResTok, err := counter.Count(bodyBlocks[0])
	if err != nil {
		return 0, 0, err
	}
	return bodyUseTok + min(chunkThreshold, bodyResTok), max(1, len(bodyRawBody)), nil
}

func pc11MeasureRecallTurns(
	workload, firstPrompt, mod001RawJSON string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (idxTok, idxBytes, bodyTok, bodyBytes int, err error) {
	const (
		userMsgID = "00000000-0000-4000-8000-000000000201"
		toolMsgID = "00000000-0000-4000-8000-000000000202"
		asstMsgID = "00000000-0000-4000-8000-000000000203"
	)
	// Authored command reading mod001.go yields both read and command handles.
	mod001Handles := []string{"read#1", "command#1"}
	anchorQuery := "H48Anchor001"
	if workload == "restart_mid_session" {
		anchorQuery = "H48RestartAnchor001"
	}
	idxTok, idxBytes, idxRes, err := pc11MeasureRecallIndexTurn(workload, anchorQuery, firstPrompt, mod001RawJSON, userMsgID, toolMsgID, asstMsgID, mod001Handles, chunkThreshold, counter)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	bodyTok, bodyBytes, err = pc11MeasureRecallRecordTurn(idxRes, mod001RawJSON, chunkThreshold, counter)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return idxTok, idxBytes, bodyTok, bodyBytes, nil
}

// pc11ScriptedModReadParams returns the exact scripted (callID, relPath, modIdx,
// readIdx) for a module-read coordinator step, keeping file/module index separate
// from handle number and matching host_48cell_matrix_test.go:971,1524-1544:
//   - implementation_long: steps 2..totalCoord-4 -> call_h48_%03d, modIdx=readIdx=step-1
//   - review_short: steps 2..totalCoord-2 -> call_h48_%03d, modIdx=readIdx=step-1
//   - restart_mid_session: Boot 1 steps 2..150 -> call_rb_%03d, modIdx=readIdx=step-1;
//     step 151 is checkpoint+Boot2 prompt (skips mod150); Boot 2 steps 152..totalCoord-2
//     -> call_rb_%03d, modIdx=step-1 (151..297), readIdx=step-2 (150..296).
func pc11ScriptedModReadParams(workload string, step, totalCoord int) (callID, relPath string, modIdx, readIdx int, ok bool) {
	switch workload {
	case "implementation_long":
		if step >= 2 && step <= totalCoord-4 {
			idx := step - 1
			return fmt.Sprintf("call_h48_%03d", idx), fmt.Sprintf("pkg/mod%03d.go", idx), idx, idx, true
		}
	case "review_short":
		if step >= 2 && step <= totalCoord-2 {
			idx := step - 1
			return fmt.Sprintf("call_h48_%03d", idx), fmt.Sprintf("pkg/mod%03d.go", idx), idx, idx, true
		}
	case "restart_mid_session":
		if step >= 2 && step <= 150 {
			idx := step - 1
			return fmt.Sprintf("call_rb_%03d", idx), fmt.Sprintf("pkg/mod%03d.go", idx), idx, idx, true
		}
		if step >= 152 && step <= totalCoord-2 {
			modIdx = step - 1
			readIdx = step - 2
			return fmt.Sprintf("call_rb_%03d", modIdx), fmt.Sprintf("pkg/mod%03d.go", modIdx), modIdx, readIdx, true
		}
	}
	return "", "", 0, 0, false
}

// pc11MeasureModReadStep measures one scripted module-read step with its exact
// per-step callID, module file body, per-read handle number, source coverage,
// and exact stored tool-result body bytes (canonical_window.go:353-369).
func pc11MeasureModReadStep(
	workload, windowMode, callID, relPath string,
	modIdx, readIdx, chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (turnMin, turnCap, turnBinding, turnFitBinding, turnBodyBytes int, err error) {
	filler := ""
	if workload == "implementation_long" {
		if windowMode == "1m_explicit" {
			filler = strings.Repeat("// sustained explicit-1M implementation verification evidence line\n", 48)
		} else {
			filler = strings.Repeat("// implementation module verification evidence line\n", 14)
		}
	}
	var modFile string
	if workload == "restart_mid_session" {
		hiddenLine := ""
		if modIdx == 1 {
			hiddenLine = fmt.Sprintf("const hiddenH48Restart = %q\n", fmt.Sprintf("HIDDEN_H48_RESTART_%s", strings.ToUpper(windowMode)))
		}
		modFile = fmt.Sprintf("package h48rb\n\n// source: %s\nfunc H48RestartAnchor%03d() string { return \"rb-%03d\" }\n%s", relPath, modIdx, modIdx, hiddenLine)
	} else {
		hiddenLine := ""
		if modIdx == 1 {
			hiddenLine = fmt.Sprintf("const hiddenH48 = %q\n", fmt.Sprintf("HIDDEN_H48_%s_%s", strings.ToUpper(workload), strings.ToUpper(windowMode)))
		}
		modFile = fmt.Sprintf("package h48pkg\n\n// source: %s\nfunc H48Anchor%03d() string { return \"v-%03d\" }\n%s%s", relPath, modIdx, modIdx, hiddenLine, filler)
	}
	modArgs := fmt.Sprintf(`{"command":"cat %s"}`, relPath)
	modUse := "command:" + modArgs
	blocks, rawJSON, err := pc11ProjectCommandResultBlocksForRead(callID, relPath, modFile, readIdx)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	turnMin, err = pc11CountPair(counter, modFile, modUse)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	rawCap, err := pc11CountAnthropicTurn(counter, modUse, blocks...)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	rawBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(modArgs) + tokenest.EstimateDefault(rawJSON)
	rawFitBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(modArgs) + tokenest.EstimateDefault(blocks[0])
	return turnMin, min(chunkThreshold, rawCap), min(chunkThreshold, rawBind), min(chunkThreshold, rawFitBind), max(1, len(rawJSON)), nil
}

type pc11ModReadSizes struct {
	firstMin, firstCap, firstBinding, firstFitBinding int
	turnMin                                           int
	turnCap, turnBinding, turnFitBinding              int // 1-digit command#2..9
	turnCap2, turnBinding2, turnFitBinding2           int // 2-digit command#10..99
	turnCap3, turnBinding3, turnFitBinding3           int // 3-digit command#100..297
	openaiToolCallDelta                               int
	mod001RawJSON                                     string
}

func pc11MeasureModReadTurns(
	workload, windowMode string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (pc11ModReadSizes, error) {
	filler := ""
	if workload == "implementation_long" {
		if windowMode == "1m_explicit" {
			filler = strings.Repeat("// sustained explicit-1M implementation verification evidence line\n", 48)
		} else {
			filler = strings.Repeat("// implementation module verification evidence line\n", 14)
		}
	}
	var mod001File, mod002File string
	callPrefix := "call_h48_"
	if workload == "restart_mid_session" {
		callPrefix = "call_rb_"
		hiddenSentinel := fmt.Sprintf("HIDDEN_H48_RESTART_%s", strings.ToUpper(windowMode))
		mod001File = fmt.Sprintf("package h48rb\n\n// source: pkg/mod001.go\nfunc H48RestartAnchor001() string { return \"rb-001\" }\nconst hiddenH48Restart = %q\n", hiddenSentinel)
		mod002File = "package h48rb\n\n// source: pkg/mod002.go\nfunc H48RestartAnchor002() string { return \"rb-002\" }\n"
	} else {
		hiddenSentinel := fmt.Sprintf("HIDDEN_H48_%s_%s", strings.ToUpper(workload), strings.ToUpper(windowMode))
		// Step 2 (mod001.go) carries the hidden sentinel; steps >= 3 (mod002.go+) do NOT.
		mod001File = fmt.Sprintf("package h48pkg\n\n// source: pkg/mod001.go\nfunc H48Anchor001() string { return \"v-001\" }\nconst hiddenH48 = %q\n%s", hiddenSentinel, filler)
		mod002File = fmt.Sprintf("package h48pkg\n\n// source: pkg/mod002.go\nfunc H48Anchor002() string { return \"v-002\" }\n%s", filler)
	}
	mod001Args := `{"command":"cat pkg/mod001.go"}`
	mod002Args := `{"command":"cat pkg/mod002.go"}`
	mod001Use := "command:" + mod001Args
	mod002Use := "command:" + mod002Args

	measureBucket := func(callID, relPath, body, useText, argsText string, cmdSeq int) (capTok, bindTok, fitBindTok int, rawJSON string, err error) {
		blocks, raw, bErr := pc11ProjectCommandResultBlocksForRead(callID, relPath, body, cmdSeq)
		if bErr != nil {
			return 0, 0, 0, "", bErr
		}
		turnCap, cErr := pc11CountAnthropicTurn(counter, useText, blocks...)
		if cErr != nil {
			return 0, 0, 0, "", cErr
		}
		// Canonical binding counts matching compaction.EstimateMessagesTokens:
		// - Unprojected stored api.Message rows (compaction.go:76 background compaction).
		// - Publisher-projected api.Message rows (assembly/engine.go:352 -> request_fit.go:103).
		bind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(argsText) + tokenest.EstimateDefault(raw)
		fitBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(argsText) + tokenest.EstimateDefault(blocks[0])
		return min(chunkThreshold, turnCap), min(chunkThreshold, bind), min(chunkThreshold, fitBind), raw, nil
	}

	firstCap, firstBind, firstFitBind, mod001RawJSON, err := measureBucket(callPrefix+"001", "pkg/mod001.go", mod001File, mod001Use, mod001Args, 1)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnCap, turnBind, turnFitBind, _, err := measureBucket(callPrefix+"002", "pkg/mod002.go", mod002File, mod002Use, mod002Args, 2)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnCap2, turnBind2, turnFitBind2, _, err := measureBucket(callPrefix+"010", "pkg/mod010.go", mod002File, `command:{"command":"cat pkg/mod010.go"}`, `{"command":"cat pkg/mod010.go"}`, 10)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnCap3, turnBind3, turnFitBind3, _, err := measureBucket(callPrefix+"100", "pkg/mod100.go", mod002File, `command:{"command":"cat pkg/mod100.go"}`, `{"command":"cat pkg/mod100.go"}`, 100)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	firstMin, err := pc11CountPair(counter, mod001File, mod001Use)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	turnMin, err := pc11CountPair(counter, mod002File, mod002Use)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	// OpenAI tool_call JSON framing delta vs Anthropic "name:args" (wire_openai.go:183-190).
	openaiToolCallDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(2), "command", mod002Args)
	if err != nil {
		return pc11ModReadSizes{}, err
	}
	return pc11ModReadSizes{
		firstMin:            firstMin,
		firstCap:            firstCap,
		firstBinding:        firstBind,
		firstFitBinding:     firstFitBind,
		turnMin:             turnMin,
		turnCap:             turnCap,
		turnBinding:         turnBind,
		turnFitBinding:      turnFitBind,
		turnCap2:            turnCap2,
		turnBinding2:        turnBind2,
		turnFitBinding2:     turnFitBind2,
		turnCap3:            turnCap3,
		turnBinding3:        turnBind3,
		turnFitBinding3:     turnFitBind3,
		openaiToolCallDelta: openaiToolCallDelta,
		mod001RawJSON:       mod001RawJSON,
	}, nil
}

// pc11ScriptedWorkerCharter is the single shared scripted worker charter used
// by both pc11RenderWorkerAssignmentPrompt and pc11CountWorkerRoundInject.
func pc11ScriptedWorkerCharter() api.WorkerTaskCharter {
	return api.WorkerTaskCharter{
		Goal:     "Inspect worker_a.go and report WorkerAnchorA.",
		DoneWhen: []string{"Return grounded results for the focused assignment."},
	}
}

func pc11RenderWorkerAssignmentPrompt() (string, error) {
	const (
		synthSessionID = "00000000-0000-4000-8000-000000000031"
		synthJobID     = "00000000-0000-4000-8000-000000000032"
	)
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	stockCatalog, err := pc11ResolveStockCatalog()
	if err != nil {
		return "", err
	}
	reader, err := prompts.DeclaredReader(stockCatalog, orchestration.ProfileRepoResearcher)
	if err != nil {
		return "", fmt.Errorf("declared reader for worker assignment: %w", err)
	}
	scope := api.TaskScope{Mode: "read"}
	preamble, err := worker.RenderWorkerTaskPreamble(context.Background(), renderer, reader, synthSessionID, "/workspace", nil, &scope)
	if err != nil {
		return "", fmt.Errorf("render worker task preamble: %w", err)
	}
	// On round 1, composeWorkerTaskAssignment (internal/app/worker_assignment.go:66)
	// runs before ChildSessionID is assigned, so WorkerName is empty in the rendered
	// assignment block.
	in := inject.WorkerTaskAssignmentInput{
		Reader:      reader,
		SessionID:   synthSessionID,
		ProjectDir:  "/workspace",
		AgentType:   orchestration.ProfileRepoResearcher,
		WorkerJobID: synthJobID,
		Scope:       scope,
		Charter:     pc11ScriptedWorkerCharter(),
	}
	assignment, err := inject.RenderWorkerTaskAssignment(context.Background(), renderer, in)
	if err != nil {
		return "", err
	}
	return worker.JoinWorkerAssignment(preamble, assignment), nil
}

func pc11MeasureWorkerTurns(chunkThreshold int, counter promptcachesim.UnitCounter) (promptTok, readTok int, err error) {
	assignment, err := pc11RenderWorkerAssignmentPrompt()
	if err != nil {
		return 0, 0, err
	}
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	startedKick, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}).
		RenderGuidance(context.Background(), "worker-task-started", map[string]any{"agent_type": orchestration.ProfileRepoResearcher})
	if err != nil {
		return 0, 0, fmt.Errorf("render worker-task-started guidance: %w", err)
	}
	promptTok, err = pc11CountPair(counter, assignment, strings.TrimSpace(startedKick))
	if err != nil {
		return 0, 0, err
	}
	workerFile := "package workerpkg\n\nconst hiddenWorkerA = \"HIDDEN_WORKER_A_9101\"\nfunc WorkerAnchorA() string { return hiddenWorkerA }\n"
	wBlocks, _, err := pc11ProjectCommandResultBlocks("call_w_a_1", workerFile)
	if err != nil {
		return 0, 0, err
	}
	workerReadTok, err := pc11CountAnthropicTurn(counter, `command:{"command":"cat worker_a.go"}`, wBlocks...)
	if err != nil {
		return 0, 0, err
	}
	return promptTok, min(chunkThreshold, workerReadTok), nil
}

func measurePC11ScriptedOccurrences(
	workload, windowMode, routeKind, renderedRootAgentsMD string,
	chunkThreshold int,
	counter promptcachesim.UnitCounter,
) (pc11ScriptedOccurrenceSizes, error) {
	// Route-specific AGENTS.md placement (no double-counting):
	// - direct_claude: root AGENTS.md delivered in messages[0] under 5m history.
	// - automatic_prefix: delivered as role=system message in standing prefix.
	// Skip absent preHistoryAgentsMD so counter.Count("") does not add a phantom token.
	firstPrompt := host48FirstPrompt(workload)
	var firstTok int
	var err error
	if routeKind == "direct_claude" && renderedRootAgentsMD != "" {
		firstTok, err = pc11CountPair(counter, renderedRootAgentsMD, firstPrompt)
	} else {
		firstTok, err = counter.Count(firstPrompt)
	}
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	ckptReply, boot2Prompt := host48RestartBoot2CheckpointAndPrompt()
	restartCkptTok, err := counter.Count(ckptReply)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	restartBoot2PromptTok, err := counter.Count(boot2Prompt)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	restartBoot2Tok := restartCkptTok + restartBoot2PromptTok
	reqTaskRaw, err := literaljson.Marshal(turnload.RequestToolsResult{
		Need:   "task",
		Loaded: []string{"task"},
		Note:   "Loaded schemas are on the next model call; this turn continues automatically.",
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	reqTaskBlocks, err := pc11ProjectGenericToolBlocks("request_tools", "call_00000001", string(reqTaskRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	reqTaskArgs := `{"need":"task"}`
	reqTaskTok, err := pc11CountAnthropicTurn(counter, "request_tools:"+reqTaskArgs, reqTaskBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiReqTaskDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "request_tools", reqTaskArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutTok, oaiFanoutDelta, fanoutBodyBytes, err := pc11MeasureFanoutDispatch3WithOAIDelta(chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	// Derive wait park response, 3 durable worker summaries, and host loop-wake
	// text directly from production protocol builders (wait_tool.go:208-218,
	// summaries.go:170,207, submissions/dispatch.go:62, watch_selection.go:117).
	fixedWakeAt := time.Date(2026, 12, 14, 10, 33, 0, 0, time.UTC)
	waitRaw, err := literaljson.Marshal(loopwake.WaitToolResult{
		Status:     "parked",
		LeaseID:    "00000000-0000-4000-8000-000000000051",
		Reason:     "Waiting",
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		WakeAt:     fixedWakeAt.Format(time.RFC3339),
		TimeoutMS:  loopwake.DefaultWaitSeconds * 1000,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	waitBlocks, err := pc11ProjectGenericToolBlocks("wait", "call_wf_wait_workers", string(waitRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	waitArgs := `{"conditions":[{"kind":"all_workers_idle"}]}`
	waitWakeParts := append([]string(nil), waitBlocks...)
	waitWakeBodyBytes := len(waitRaw)
	// When wait() is called with empty assistant prose after dispatching workers,
	// mid_turn_note.go:61-62,130-143,182 renders coordinator-mid-turn-host-progress.md
	// and commits an api.MessageKindAgentNote row into the transcript.
	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	templateEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: moduleRoot})
	midTurnBody, mErr := templateEngine.Render(context.Background(), "guidance/coordinator-mid-turn-host-progress", map[string]any{
		"workers": []map[string]any{
			{"agent_type": orchestration.ProfileRepoResearcher, "status": "pending"},
			{"agent_type": orchestration.ProfileRepoResearcher, "status": "pending"},
			{"agent_type": orchestration.ProfileRepoResearcher, "status": "pending"},
		},
	})
	if mErr != nil {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("render mid-turn host progress: %w", mErr)
	}
	midTurnBody = strings.TrimSpace(midTurnBody)
	if midTurnBody == "" {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("render mid-turn host progress returned empty")
	}
	const midTurnMsgID = "00000000-0000-4000-8000-000000000080"
	projNote := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{{
		ID:         midTurnMsgID,
		Role:       api.MessageRoleAssistant,
		Kind:       api.MessageKindAgentNote,
		Origin:     api.MessageOriginHost,
		Authority:  api.ContentAuthorityNone,
		TrustTier:  api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityTranscript,
		Content:    midTurnBody,
	}})
	matchedMidTurn := ""
	for _, pm := range projNote {
		if pm.ID == midTurnMsgID {
			matchedMidTurn = pm.Content
			break
		}
	}
	if matchedMidTurn == "" {
		return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("project mid-turn host progress returned empty")
	}
	waitWakeParts = append(waitWakeParts, matchedMidTurn)
	waitWakeBodyBytes += len(midTurnBody)
	var workerDigests []struct {
		worker string
		handle string
		digest string
	}
	for _, spec := range []struct {
		workerName string
		filePath   string
		anchor     string
		jobID      string
		childID    string
		msgID      string
		handle     string
	}{
		{"worker-a", "worker_a.go", "WorkerAnchorA", "00000000-0000-4000-8000-000000000061", "00000000-0000-4000-8000-000000000071", "00000000-0000-4000-8000-000000000081", "00000000-0000-4000-8000-000000000091"},
		{"worker-b", "worker_b.go", "WorkerAnchorB", "00000000-0000-4000-8000-000000000062", "00000000-0000-4000-8000-000000000072", "00000000-0000-4000-8000-000000000082", "00000000-0000-4000-8000-000000000092"},
		{"worker-c", "worker_c.go", "WorkerAnchorC", "00000000-0000-4000-8000-000000000063", "00000000-0000-4000-8000-000000000073", "00000000-0000-4000-8000-000000000083", "00000000-0000-4000-8000-000000000093"},
	} {
		brief := fmt.Sprintf("Inspected %s and verified %s.", spec.filePath, spec.anchor)
		proof := workercompletion.WorkerCompletionProof{
			SurveyTools:  []string{"command"},
			ReceiptCount: 1,
		}
		report := workercompletion.EnrichWorkerCompletionReport(workercompletion.WorkerCompletionReport{
			LegStatus:     "complete",
			Brief:         brief,
			ObjectivesMet: []string{"inspect " + spec.filePath},
		}, proof, string(api.WorkerSummaryStatusComplete))
		digest := workercompletion.FormatWorkerDigest(
			orchestration.ProfileRepoResearcher, spec.workerName, string(api.WorkerSummaryStatusComplete), brief, proof, report,
		)
		workerDigests = append(workerDigests, struct {
			worker string
			handle string
			digest string
		}{worker: spec.workerName, handle: spec.handle, digest: digest})
		envText := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
			Worker:         spec.workerName,
			JobID:          spec.jobID,
			ChildSessionID: spec.childID,
			AgentType:      orchestration.ProfileRepoResearcher,
			State:          string(api.WorkerSummaryStatusComplete),
			Summary:        brief,
			Digest:         digest,
			Proof:          proof,
			Report:         report,
		})
		projSummary := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{{
			ID:         spec.msgID,
			Role:       api.MessageRoleUser,
			Origin:     api.MessageOriginHost,
			Authority:  api.ContentAuthorityNone,
			TrustTier:  api.ContentTrustTierTrusted,
			Visibility: api.MessageVisibilityTranscript,
			Content:    envText,
			ContentParts: []api.MessageContentPart{{
				Content:   envText,
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierTrusted,
			}},
		}})
		matchedSummary := ""
		for _, pm := range projSummary {
			if pm.ID == spec.msgID {
				matchedSummary = pm.Content
				break
			}
		}
		if matchedSummary == "" {
			return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("project worker summary %s returned empty", spec.workerName)
		}
		waitWakeParts = append(waitWakeParts, matchedSummary)
		waitWakeBodyBytes += len(envText)
	}
	// outcome_delivery.go:147 -> nudges.go:201-221 ("A per-subject fact queues
	// beside the same kick for other subjects") -> kick/render.go:68-111: each of
	// the 3 distinct completingJobID subjects can queue its own WorkerTaskFinished
	// host kick with progress_closure_armed=true and its settled worker digest.
	for _, wd := range workerDigests {
		kickBody, kErr := templateEngine.Render(context.Background(), "guidance/coordinator-worker-task-finished", map[string]any{
			"progress_closure_armed":      true,
			"progress_open_items":         1,
			"profile_has_update_progress": true,
			"profile_has_wait":            true,
			"profile_has_task":            true,
			"siblings_in_flight":          0,
			"results_pending":             0,
			"worker_digest":               wd.digest,
			"worker_result": map[string]any{
				"worker":        wd.worker,
				"leg_status":    "complete",
				"result_handle": wd.handle,
				"acknowledged":  false,
			},
		})
		if kErr != nil {
			return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("render worker_task_finished kick (%s): %w", wd.worker, kErr)
		}
		kickBody = strings.TrimSpace(kickBody)
		if kickBody == "" {
			return pc11ScriptedOccurrenceSizes{}, fmt.Errorf("render worker_task_finished kick (%s) returned empty", wd.worker)
		}
		waitWakeParts = append(waitWakeParts, kickBody)
		waitWakeBodyBytes += len(kickBody)
	}
	wakeText := loopwake.WaitEndedText(awaitstore.Condition{
		Kind:    "all_workers_idle",
		Outcome: "satisfied",
		Report:  "No workers are pending or running.",
	})
	waitWakeParts = append(waitWakeParts, wakeText)
	waitWakeBodyBytes += len(wakeText)
	waitWakeTok, err := pc11CountAnthropicTurn(counter, "wait:"+waitArgs, waitWakeParts...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiWaitDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "wait", waitArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	const synthProgressScopeID = "00000000-0000-4000-8000-000000000041"
	updProgSnap := progress.ForRequest(
		synthProgressScopeID,
		progress.NewSnapshot("", progress.Row{ID: "p1", State: progress.ProgressStateDone, Label: "wiring test plan"}),
	)
	updProgRaw, err := literaljson.Marshal(map[string]any{
		"status":                "updated",
		"document_changed":      true,
		"state_changed":         true,
		"added_item_ids":        []string{},
		"closed_item_ids":       []string{"p1"},
		"removed_item_ids":      []string{},
		"acknowledged_results":  []string{},
		"reconciliation_status": "not_requested",
		"snapshot":              updProgSnap,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	updProgBlocks, err := pc11ProjectGenericToolBlocks("update_progress", "call_wf_progress_done", string(updProgRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	updProgArgs := `{"update":[{"id":"p1","state":"done"}]}`
	updProgTok, err := pc11CountAnthropicTurn(counter, "update_progress:"+updProgArgs, updProgBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiUpdProgDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "update_progress", updProgArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	// worker_fanout step 5 update_progress acknowledges all 3 UUID worker result
	// handles (workerrecords/rounds.go:297, update_progress.go:66-76).
	fanoutAckHandles := []string{
		"00000000-0000-4000-8000-000000000091",
		"00000000-0000-4000-8000-000000000092",
		"00000000-0000-4000-8000-000000000093",
	}
	fanoutUpdProgRaw, err := literaljson.Marshal(map[string]any{
		"status":                "updated",
		"document_changed":      true,
		"state_changed":         true,
		"added_item_ids":        []string{},
		"closed_item_ids":       []string{"p1"},
		"removed_item_ids":      []string{},
		"acknowledged_results":  fanoutAckHandles,
		"reconciliation_status": "reconciled",
		"snapshot":              updProgSnap,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutUpdProgBlocks, err := pc11ProjectGenericToolBlocks("update_progress", "call_wf_progress_done", string(fanoutUpdProgRaw))
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutUpdProgArgsBytes, err := json.Marshal(map[string]any{
		"update":              []any{map[string]any{"id": "p1", "state": "done"}},
		"acknowledge_results": fanoutAckHandles,
	})
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	fanoutUpdProgArgs := string(fanoutUpdProgArgsBytes)
	fanoutUpdProgTok, err := pc11CountAnthropicTurn(counter, "update_progress:"+fanoutUpdProgArgs, fanoutUpdProgBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	oaiFanoutUpdProgDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(1), "update_progress", fanoutUpdProgArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	modSizes, err := pc11MeasureModReadTurns(workload, windowMode, chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeArgs, err := pc11ScriptedWriteImplArgsJSON(windowMode)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeBlocks, writeRaw, err := pc11ProjectCommandResultBlocksWithEffects("call_h48_write_296", "", "", 296, 1)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeImplTok, err := pc11CountAnthropicTurn(counter, "command:"+writeArgs, writeBlocks...)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	writeImplBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(writeArgs) + tokenest.EstimateDefault(writeRaw)
	writeImplFitBind := tokenest.EstimateDefault("command") + tokenest.EstimateDefault(writeArgs) + tokenest.EstimateDefault(writeBlocks[0])
	oaiWriteImplDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(296), "command", writeArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	recIdxTok, recIdxBytes, recBodyTok, recBodyBytes, err := pc11MeasureRecallTurns(workload, firstPrompt, modSizes.mod001RawJSON, chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	anchorQuery := "H48Anchor001"
	if workload == "restart_mid_session" {
		anchorQuery = "H48RestartAnchor001"
	}
	recIdxArgs := fmt.Sprintf(`{"history":{"search":%q,"through_ord":900}}`, anchorQuery)
	oaiRecIdxDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(2), "recall", recIdxArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	recBodyArgs := `{"record":{"body_part":1,"message_id":"00000000-0000-4000-8000-000000000202","source_seq":6}}`
	oaiRecBodyDelta, err := pc11OpenAIToolCallDelta(counter, pc11HostToolCallID(2), "recall", recBodyArgs)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	workerPromptTok, workerReadTok, err := pc11MeasureWorkerTurns(chunkThreshold, counter)
	if err != nil {
		return pc11ScriptedOccurrenceSizes{}, err
	}
	return pc11ScriptedOccurrenceSizes{
		firstUserPrompt:            firstTok,
		firstUserPromptBinding:     tokenest.EstimateDefault(firstPrompt),
		firstUserPromptBytes:       max(1, len(firstPrompt)),
		requestToolsTask:           min(chunkThreshold, reqTaskTok),
		requestToolsTaskBytes:      max(1, len(reqTaskRaw)),
		fanoutDispatch3:            fanoutTok,
		fanoutDispatch3Bytes:       fanoutBodyBytes,
		fanoutWaitWake:             min(chunkThreshold, waitWakeTok),
		fanoutWaitWakeBytes:        max(1, waitWakeBodyBytes),
		fanoutUpdateProgress:       min(chunkThreshold, fanoutUpdProgTok),
		fanoutUpdateProgressBytes:  max(1, len(fanoutUpdProgRaw)),
		updateProgress:             min(chunkThreshold, updProgTok),
		updateProgressBytes:        max(1, len(updProgRaw)),
		catModFirstMin:             modSizes.firstMin,
		catModFirstCap:             modSizes.firstCap,
		catModFirstBinding:         modSizes.firstBinding,
		catModFirstFitBinding:      modSizes.firstFitBinding,
		catModTurnMin:              modSizes.turnMin,
		catModTurnCap:              modSizes.turnCap,
		catModTurnBinding:          modSizes.turnBinding,
		catModTurnFitBinding:       modSizes.turnFitBinding,
		catModTurnCap2:             modSizes.turnCap2,
		catModTurnBinding2:         modSizes.turnBinding2,
		catModTurnFitBinding2:      modSizes.turnFitBinding2,
		catModTurnCap3:             modSizes.turnCap3,
		catModTurnBinding3:         modSizes.turnBinding3,
		catModTurnFitBinding3:      modSizes.turnFitBinding3,
		openaiToolCallDelta:        modSizes.openaiToolCallDelta,
		openaiRequestToolsDelta:    oaiReqTaskDelta,
		openaiFanoutDispatch3Delta: oaiFanoutDelta,
		openaiWaitDelta:            oaiWaitDelta,
		openaiFanoutUpdProgDelta:   oaiFanoutUpdProgDelta,
		openaiUpdateProgressDelta:  oaiUpdProgDelta,
		openaiWriteImplDelta:       oaiWriteImplDelta,
		openaiRecallIndexDelta:     oaiRecIdxDelta,
		openaiRecallRecordDelta:    oaiRecBodyDelta,
		writeImplTurn:              min(chunkThreshold, writeImplTok),
		writeImplBinding:           min(chunkThreshold, writeImplBind),
		writeImplFitBinding:        min(chunkThreshold, writeImplFitBind),
		writeImplBytes:             max(1, len(writeRaw)),
		restartBoot2Turn:           min(chunkThreshold, restartBoot2Tok),
		restartCkptTok:             min(chunkThreshold, restartCkptTok),
		restartCkptBytes:           max(1, len(ckptReply)),
		restartBoot2PromptTok:      min(chunkThreshold, restartBoot2PromptTok),
		restartBoot2PromptBytes:    max(1, len(boot2Prompt)),
		recallIndexTurn:            recIdxTok,
		recallIndexBytes:           recIdxBytes,
		recallRecordTurn:           recBodyTok,
		recallRecordBytes:          recBodyBytes,
		workerPromptTurn:           workerPromptTok,
		workerReadTurn:             workerReadTok,
	}, nil
}

type pc11ExecutableSourceCounts struct {
	coordStandingMin         int
	coordStandingDriver      int
	coordStandingPromptOnly  int // standing prompt without tools (in req.Messages, billing counter)
	coordStandingToolsOnly   int // active tool schemas wire count (in req.Tools, excluded from TranscriptEstimate)
	coordFitToolsOnly        int // active tool schemas foreground fit count (modelcall/request_budget.go:61-65)
	fitStandingPromptOnly    int // host tokenest.EstimateDefault standing prompt (independent of billing counter)
	fitPreHistoryAgentsMD    int // host tokenest.EstimateDefault root AGENTS.md (independent of billing counter)
	fitVolatileTailBase      int // host tokenest.EstimateDefault volatile tail (independent of billing counter)
	fitVolatileTailFanoutP2  int // host tokenest.EstimateDefault worker_fanout step 2 volatile tail (implement-spawn)
	fitVolatileTailWorkers   int // host tokenest.EstimateDefault worker-phase volatile tail
	fitVolatileTailFanoutP4  int // host tokenest.EstimateDefault worker_fanout step 4 (implement_overlay_promote) volatile tail
	fitVolatileTailFanoutP5  int // host tokenest.EstimateDefault worker_fanout step 5 (implement_synthesis) volatile tail
	fitFanoutPhase2Driver    int // host tokenest.EstimateDefault fanout phase 2 frame
	fitFanoutPhase3Driver    int // host tokenest.EstimateDefault fanout phase 3 frame
	fitFanoutPhase4Driver    int // host tokenest.EstimateDefault fanout phase 4 (implement_overlay_promote) frame
	fitFanoutPhase5Driver    int // host tokenest.EstimateDefault fanout phase 5 (implement_synthesis) frame
	openaiToolsWrapperDelta  int // wire_openai.go:88 {"type":"function","function":...} delta for active tools
	preHistoryAgentsMDTokens int // root AGENTS.md (in projection.frame on BOTH routes, billing counter)
	fanoutPhase2Driver       int
	fanoutPhase3Driver       int
	fanoutPhase3Min          int
	fanoutPhase4Driver       int
	fanoutPhase4Min          int
	fanoutPhase5Driver       int
	fanoutPhase5Min          int
	workerStandingMin        int
	occ                      pc11ScriptedOccurrenceSizes
	volatileTailBase         int
	volatileTailFanoutP2     int // worker_fanout step 2 volatile tail (implement-spawn when task offered)
	volatileTailWorkers      int
	volatileTailFanoutP4     int // worker_fanout step 4 (implement_overlay_promote) volatile tail
	volatileTailFanoutP5     int // worker_fanout step 5 (implement_synthesis) volatile tail
	turnStatePending         int // SeedProgress pending turn-state inject (billing counter)
	turnStateFanoutAck       int // SeedProgress pending + 3 unaccounted worker results + delivered roster (worker_fanout step 4)
	turnStateFanoutSynth     int // idle worker roster turn-state inject on implement_synthesis (worker_fanout step 5)
	turnStateDone            int // SeedProgress done turn-state inject (billing counter)
	fitTurnStatePending      int // host tokenest.EstimateDefault pending turn-state inject
	fitTurnStateFanoutAck    int // host tokenest.EstimateDefault pending + 3 unaccounted worker results + delivered roster
	fitTurnStateFanoutSynth  int // host tokenest.EstimateDefault idle worker roster on implement_synthesis
	fitTurnStateDone         int // host tokenest.EstimateDefault done turn-state inject
	workerVolatileTail       int
	hostEstOcc               pc11ScriptedOccurrenceSizes // host tokenest.EstimateDefault fallback sizes (never wire/provider)
}

// pc11HostEstimateCounter wraps tokenest.EstimateDefault as a UnitCounter so
// host foreground-fit and canonical transcript estimates stay strictly decoupled
// from simulator billing-unit counters.
func pc11HostEstimateCounter() promptcachesim.UnitCounter {
	return promptcachesim.NewFixtureCounter("pc11-host-tokenest", tokenest.EstimateDefault)
}

// pc11ProviderUsageCounter matches host_48cell_matrix_test.go:828's loopback
// provider usage tokenizer (max(1, len(s)/4) on both routes), independent of
// the ceiling-gate's billing UnitCounter.
func pc11ProviderUsageCounter() promptcachesim.UnitCounter {
	return promptcachesim.NewFixtureCounter("pc11-provider-usage-char4", func(s string) int {
		return max(1, len(s)/4)
	})
}

// pc11CompileSurfaceToolPlan compiles the host tool plan for surfaceID using
// surface.CompileToolPlan so Ask surfaces (observe_investigate) automatically
// receive applyAskCatalogCeiling and workflow-inactive ask_user/update_progress
// clamping (surface/profile.go:352-374).
func pc11CompileSurfaceToolPlan(surfaceID string) (prompts.Reader, error) {
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("load tool profiles: %w", err)
	}
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("load bundled tool schemas: %w", err)
	}
	mode := api.SessionModeAgent
	if surfaceID == "observe_investigate" {
		mode = api.SessionModeAsk
	}
	askMode := mode == api.SessionModeAsk
	plan, err := surface.CompileToolPlan(surface.TurnProfile{
		SurfaceID:   surfaceID,
		SessionMode: mode,
	}, 1)
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("compile surface tool plan %s: %w", surfaceID, err)
	}
	declaredAgents := spawn.AmbientAllowedAgents()
	if askMode {
		declaredAgents = prompts.ReadOnlyAgents(declaredAgents)
	}
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	constrainedProfiles, err := pc11ConstrainSessionProfiles(toolProfiles, askMode)
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("constrain tool profiles %s: %w", surfaceID, err)
	}
	offered := plan.ImmediateNames()
	metas, projectedSchemas, err := pc11ProjectToolMetas(schemas, constrainedProfiles, prompts.CoordinatorProfileID, offered, askMode)
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("project tool schemas %s: %w", surfaceID, err)
	}
	// preparation.go:29-40 (TurnTools.Projection): ProjectedSchemas carries both
	// deferred and immediate callable tool schemas.
	if deferred := plan.DeferredNames(); len(deferred) > 0 {
		_, defSchemas, dErr := pc11ProjectToolMetas(schemas, constrainedProfiles, prompts.CoordinatorProfileID, deferred, askMode)
		if dErr != nil {
			return prompts.Reader{}, fmt.Errorf("project deferred tool schemas %s: %w", surfaceID, dErr)
		}
		for name, schema := range defSchemas {
			if _, exists := projectedSchemas[name]; !exists {
				projectedSchemas[name] = schema
			}
		}
	}
	projectedOffered := make([]string, 0, len(metas))
	for _, m := range metas {
		projectedOffered = append(projectedOffered, m.Name)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		SessionMode:       string(mode),
		Profiles:          constrainedProfiles,
		Schemas:           schemas,
		RootCount:         1,
		WebSearch:         true,
		PythonSession:     toolcontract.PythonSession{HasProject: true, AskMode: askMode},
		SessionScratchDir: "/tmp/pc11-scratch",
		SpawnAllowlist:    roster.Effective,
	}, prompts.TurnProjection{
		ProfileID:        prompts.CoordinatorProfileID,
		SurfaceID:        surfaceID,
		Plan:             plan,
		Offered:          projectedOffered,
		ProjectedSchemas: projectedSchemas,
	})
	if err != nil {
		return prompts.Reader{}, fmt.Errorf("new prompt reader %s: %w", surfaceID, err)
	}
	// surface_capabilities.go:215 sets vision from the active model's catalog
	// capability (both gpt-5.4 and claude-sonnet-4-6 support vision).
	return reader.WithVision(true), nil
}

// pc11ProjectAmbientHostResources projects the bundled host-resources catalog
// through hostresources.ProjectAmbient using deterministic Linux capture
// provenance (matching BoardHostSlice's linux/amd64 capture-host provisioning;
// zero probing of the evaluating machine's PATH or OS). For the fixture's
// PromptOmit + AccessAllow states, read-only Ask surfaces (mutationCapable=false)
// omit write-only ambient toolchains (ambient.go:149-164).
func pc11ProjectAmbientHostResources(reader prompts.Reader, mutationCapable bool) (prompts.AgentPromptSurface, error) {
	return pc11ProjectAmbientHostResourcesForInventory(reader, mutationCapable, pc11LinuxCaptureHostResourceInventory)
}

// pc11LinuxCaptureHostResourceInventory lists the bundled host-resource IDs
// provisioned on the Linux amd64 capture runners that generated the archived
// matrix (paired with BoardHostSlice's linux/amd64 / go 1.27.5 provenance).
var pc11LinuxCaptureHostResourceInventory = []string{
	"bun", "clang", "cmake", "docker", "gcc", "gh-cli", "go", "make",
	"ninja", "node", "npm", "perl", "python", "ruby", "rust", "sqlite",
}

func pc11ProjectAmbientHostResourcesForInventory(reader prompts.Reader, mutationCapable bool, inventory []string) (prompts.AgentPromptSurface, error) {
	raw, err := config.Read(config.HostResources)
	if err != nil {
		return prompts.AgentPromptSurface{}, fmt.Errorf("read bundled host-resources catalog: %w", err)
	}
	cat, err := hostresources.ParseCatalog(raw, "bundled")
	if err != nil {
		return prompts.AgentPromptSurface{}, fmt.Errorf("parse bundled host-resources catalog: %w", err)
	}
	available := make(map[string]bool, len(inventory))
	for _, id := range inventory {
		available[id] = true
	}
	states := make([]hostresources.State, 0, len(cat.Resources))
	for _, def := range cat.Resources {
		if !available[def.ID] {
			continue
		}
		// hostresources/discovery.go:100-106 (realizationForPlatform): an empty
		// Platforms slice applies to every platform (e.g. gh-cli's keyring_auth use).
		var uses []hostresources.Use
		for _, r := range def.Realizations {
			if len(r.Platforms) == 0 || slices.Contains(r.Platforms, "linux") {
				uses = r.Uses
				break
			}
		}
		states = append(states, hostresources.State{
			ID:          def.ID,
			Family:      def.Family,
			Label:       def.Label,
			Category:    def.Category,
			Description: def.Description,
			DocsURL:     def.DocsURL,
			Origin:      "bundled",
			Status:      hostresources.StatusAvailable,
			HostSupport: hostresources.HostSupported,
			Access:      hostresources.AccessAllow,
			Prompt:      hostresources.PromptOmit,
			Surfaces:    slices.Clone(def.Surfaces),
			Uses:        uses,
		})
	}
	reach := hostresources.Reach{
		Surfaces: []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec},
		Role:     hostresources.RoleCoordinator,
		Offered:  hostresources.OfferedCapabilities(reader.Offered()),
	}
	ambient := hostresources.ProjectAmbient(hostresources.AmbientInput{
		Snapshot:        hostresources.Snapshot{Resources: states},
		Reach:           reach,
		MutationCapable: mutationCapable,
	})
	return prompts.AgentPromptSurface{
		HostResources:        sessionprofiles.HostResourceViews(ambient),
		HostResourcesOmitted: ambient.Omitted,
	}, nil
}

// pc11RenderCoordinatorStandingPrompt renders the actual coordinator standing
// prompt templates (expanding all {% include "partials/..." %} directives,
// prompt-unit slots, host security content-authority notice, ambient host
// resources, and offered tool procedures) using
// prompts.NewFileTemplateEngineLayers, prompts.RenderUnitSlots, and
// inject.RenderToolProceduresBlock.
func pc11RenderCoordinatorStandingPrompt(
	counter promptcachesim.UnitCounter,
	surfaceID, surfaceTpl string,
	modeTpls []string,
) (int, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000040"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	reader, err := pc11CompileSurfaceToolPlan(surfaceID)
	if err != nil {
		return 0, err
	}
	occ := map[string]any{
		"project_dir":    "/workspace",
		"skills_heading": "##",
		// workspace-roots.md:5 reads variable, label (primary root UUID from
		// CreateHarnessSession), and is_active to render "(session folder)".
		"workspace_roots": []map[string]any{
			{"variable": "", "label": "00000000-0000-4000-8000-000000000001", "is_active": true},
		},
	}
	mutationCapable := surfaceID != "observe_investigate"
	promptSurface, err := pc11ProjectAmbientHostResources(reader, mutationCapable)
	if err != nil {
		return 0, fmt.Errorf("project ambient host resources %s: %w", surfaceID, err)
	}
	surfaceVarsMap := prompts.AgentPromptSurfaceTemplateVars(promptSurface)
	for _, key := range []string{"agent_host_resources", "agent_host_resources_omitted", "agent_host_resource_uses"} {
		if val, ok := surfaceVarsMap[key]; ok {
			occ[key] = val
		}
	}
	declaredAgents := spawn.AmbientAllowedAgents()
	if surfaceID == "observe_investigate" {
		declaredAgents = prompts.ReadOnlyAgents(declaredAgents)
	}
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	if err := capability.MergeForTurn(occ, reader, roster.Effective); err != nil {
		return 0, fmt.Errorf("merge capability vars %s: %w", surfaceID, err)
	}
	if err := prompts.MergeCoordinatorPromptVars(surfaceID, prompts.ExecutionModePromptTransition{}, "", occ); err != nil {
		return 0, fmt.Errorf("merge coordinator prompt vars %s: %w", surfaceID, err)
	}
	for k, v := range spawn.PolicyTemplateVars() {
		if _, exists := occ[k]; !exists {
			occ[k] = v
		}
	}
	skillItems, err := pc11LoadStockSkillsForReader(reader)
	if err != nil {
		return 0, fmt.Errorf("load stock skills for %s: %w", surfaceID, err)
	}
	if len(skillItems) > 0 {
		occ["agent_skills"] = skillItems
	}
	vars, err := prompts.Vars(reader, occ)
	if err != nil {
		return 0, fmt.Errorf("build prompt vars %s: %w", surfaceID, err)
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	catalog, uErr := renderer.UnitCatalog()
	if uErr != nil {
		return 0, fmt.Errorf("load prompt unit catalog (%s): %w", surfaceID, uErr)
	}
	blocks, bErr := prompts.RenderUnitSlots(context.Background(), renderer, catalog, reader.Selection(), vars)
	if bErr != nil {
		return 0, fmt.Errorf("render prompt unit slots (%s): %w", surfaceID, bErr)
	}
	varsNoProc, err := prompts.Vars(reader, occ)
	if err != nil {
		return 0, fmt.Errorf("build prompt vars without procedures (%s): %w", surfaceID, err)
	}
	if len(blocks) > 0 {
		prompts.MergeUnitVars(vars, blocks)
		blocksNoProc := make(map[string]string, len(blocks))
		for k, v := range blocks {
			if k == "procedures" {
				blocksNoProc[k] = ""
				continue
			}
			blocksNoProc[k] = v
		}
		prompts.MergeUnitVars(varsNoProc, blocksNoProc)
	}
	// standing_prompt.go:162-191 joins CoordinatorCoreTemplate, ModeRefs
	// (including RunStateRunning overlay when an active workflow is bound,
	// surface/profile.go:73-75,262-265), and SurfaceTemplate with "\n\n".
	templates := make([]string, 0, 2+len(modeTpls))
	templates = append(templates, "agents/coordinator-core.md")
	templates = append(templates, modeTpls...)
	templates = append(templates, surfaceTpl)
	var parts []string
	for _, tpl := range templates {
		rendered, rErr := engine.Render(context.Background(), tpl, vars)
		if rErr != nil {
			return 0, fmt.Errorf("render %s (%s): %w", tpl, surfaceID, rErr)
		}
		renderedNoProc, npErr := engine.Render(context.Background(), tpl, varsNoProc)
		if npErr != nil {
			return 0, fmt.Errorf("render %s without procedures (%s): %w", tpl, surfaceID, npErr)
		}
		if rendered != renderedNoProc {
			return 0, fmt.Errorf("standing template %s (%s) consumed units.procedures (would double-count RenderToolProceduresBlock)", tpl, surfaceID)
		}
		if trimmed := strings.TrimSpace(rendered); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	// Apply host content-authority provenance directly through production
	// transcript.ProjectFor using surface.PublishesMidTurnText(surfaceID)
	// matching assembly/engine.go:352,357-360 (coordinator-surfaces.yaml sets
	// publishes_mid_turn_text: true for both observe_investigate and implement_investigate).
	audience := transcript.AudiencePrivate
	if surface.PublishesMidTurnText(surfaceID) {
		audience = transcript.AudiencePublisher
	}
	standingBody := strings.Join(parts, "\n\n")
	projectedSys := transcript.ProjectFor(audience, []api.Message{{
		Role:      api.MessageRoleSystem,
		Content:   standingBody,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
	}})
	if len(projectedSys) != 1 {
		return 0, fmt.Errorf("apply content provenance (%s): expected 1 system message, got %d", surfaceID, len(projectedSys))
	}
	total, cErr := counter.Count(projectedSys[0].Content)
	if cErr != nil {
		return 0, fmt.Errorf("count standing prompt (%s): %w", surfaceID, cErr)
	}
	procBlock, pErr := inject.RenderToolProceduresBlock(context.Background(), renderer, synthSessionID, reader)
	if pErr != nil {
		return 0, fmt.Errorf("render tool procedures (%s): %w", surfaceID, pErr)
	}
	if procBlock != "" {
		n, cErr := counter.Count(procBlock)
		if cErr != nil {
			return 0, fmt.Errorf("count tool procedures (%s): %w", surfaceID, cErr)
		}
		total += n
	}
	return total, nil
}

var (
	pc11StockCatalogOnce sync.Once
	pc11StockCatalog     *extpacks.EffectiveCatalog
	pc11StockCatalogErr  error
)

// pc11ResolveStockCatalog returns the isolated bundled stock extension catalog
// (never DeviceDesiredPath, so local user extensions cannot leak across hosts)
// and fails closed on resolution, nil, or boot errors. Cached via sync.Once
// because the bundled stock catalog is immutable across a test process.
func pc11ResolveStockCatalog() (*extpacks.EffectiveCatalog, error) {
	pc11StockCatalogOnce.Do(func() {
		effCatalog, err := extpacks.ResolveStockCatalog(context.Background(), nil)
		if err != nil {
			pc11StockCatalogErr = fmt.Errorf("resolve stock extension catalog: %w", err)
			return
		}
		if effCatalog == nil {
			pc11StockCatalogErr = fmt.Errorf("resolve stock extension catalog returned nil")
			return
		}
		if err := effCatalog.BootError(); err != nil {
			pc11StockCatalogErr = fmt.Errorf("stock extension catalog boot error: %w", err)
			return
		}
		pc11StockCatalog = effCatalog
	})
	return pc11StockCatalog, pc11StockCatalogErr
}

// pc11LoadStockSkillsForReader resolves the isolated bundled stock extension
// catalog (never DeviceDesiredPath, so local extension state cannot leak across
// hosts), fails closed on resolution/boot/skill errors or empty stock skills,
// and filters skills to those whose required tools reader offers, matching
// standing_prompt.go:146,224-274 (filterOccurrenceSkillsForReader).
func pc11LoadStockSkillsForReader(reader prompts.Reader) ([]map[string]any, error) {
	effCatalog, err := pc11ResolveStockCatalog()
	if err != nil {
		return nil, err
	}
	loadedSkills, diags := extpacks.LoadEffectiveSkills(effCatalog)
	for _, d := range diags {
		if d.Severity == extpacks.SeverityError {
			return nil, fmt.Errorf("stock skill diagnostic %s (%s): %s", d.Code, d.UnitID, d.Message)
		}
	}
	if len(loadedSkills) == 0 {
		return nil, fmt.Errorf("stock extension catalog yielded zero bundled skills")
	}
	sort.Slice(loadedSkills, func(i, j int) bool {
		return loadedSkills[i].Name < loadedSkills[j].Name
	})
	skillItems := make([]map[string]any, 0, len(loadedSkills))
	for _, sk := range loadedSkills {
		if !toolvocab.SkillToolsOfferedForReader(sk, reader) {
			continue
		}
		skillItems = append(skillItems, map[string]any{
			"name":        sk.Name,
			"description": sk.Description,
		})
	}
	return skillItems, nil
}

// pc11RenderImplementSpawnInject renders the host implement-spawn volatile
// guidance injected by turn_orientation.go:80-88 ONLY when task is offered
// (worker_fanout steps 2..4 after request_tools("task")).
func pc11RenderImplementSpawnInject(surfaceID string, offered []string) (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000041"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   offered,
	})
	if err != nil {
		return "", fmt.Errorf("new prompt reader %s: %w", surfaceID, err)
	}
	declaredAgents := spawn.AmbientAllowedAgents()
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block, err := inject.RenderImplementSpawnInject(
		context.Background(), renderer, synthSessionID, roster.Effective, spawn.MaxInFlightTaskWorkers, reader, false,
	)
	if err != nil {
		return "", fmt.Errorf("render implement-spawn inject (%s): %w", surfaceID, err)
	}
	return block, nil
}

// pc11RenderBoardOrientationInject renders the real host board-orientation
// volatile tail emitted on every coordinator turn (pre_history_injects.go:285-286
// re-emits turn.BoardBlock across iterations; board_inject.go:187-195) and every
// worker turn (board_inject.go:262 RenderWorkerBoardInject). The BoardSnapshot
// is derived strictly from the scripted workspace layout in
// host_48cell_matrix_test.go — never from candidate captures.
func pc11RenderBoardOrientationInject(workload, surfaceID string, isWorker bool, offered []string) (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000042"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	var reader prompts.Reader
	if isWorker {
		stockCatalog, sErr := pc11ResolveStockCatalog()
		if sErr != nil {
			return "", sErr
		}
		reader, err = prompts.DeclaredReader(stockCatalog, orchestration.ProfileRepoResearcher)
	} else {
		schemas, sErr := toolschema.LoadBundled()
		if sErr != nil {
			return "", fmt.Errorf("load bundled tool schemas for board: %w", sErr)
		}
		mode := api.SessionModeAgent
		if surfaceID == "observe_investigate" {
			mode = api.SessionModeAsk
		}
		askMode := mode == api.SessionModeAsk
		plan, pErr := surface.CompileToolPlan(surface.TurnProfile{
			SurfaceID:   surfaceID,
			SessionMode: mode,
		}, 1)
		if pErr != nil {
			return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, pErr)
		}
		declaredAgents := spawn.AmbientAllowedAgents()
		if askMode {
			declaredAgents = prompts.ReadOnlyAgents(declaredAgents)
		}
		roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
		constrainedProfiles, cErr := pc11ConstrainSessionProfiles(toolProfiles, askMode)
		if cErr != nil {
			return "", fmt.Errorf("constrain tool profiles for board %s: %w", surfaceID, cErr)
		}
		metas, projectedSchemas, pErr := pc11ProjectToolMetas(schemas, constrainedProfiles, prompts.CoordinatorProfileID, offered, askMode)
		if pErr != nil {
			return "", fmt.Errorf("project tool schemas for board %s: %w", surfaceID, pErr)
		}
		projectedOffered := make([]string, 0, len(metas))
		for _, m := range metas {
			projectedOffered = append(projectedOffered, m.Name)
		}
		reader, err = prompts.NewReader(prompts.HostFacts{
			SessionMode:       string(mode),
			Profiles:          constrainedProfiles,
			Schemas:           schemas,
			RootCount:         1,
			WebSearch:         true,
			PythonSession:     toolcontract.PythonSession{HasProject: true, AskMode: askMode},
			SessionScratchDir: "/tmp/pc11-scratch",
			SpawnAllowlist:    roster.Effective,
		}, prompts.TurnProjection{
			ProfileID:        prompts.CoordinatorProfileID,
			SurfaceID:        surfaceID,
			Plan:             plan,
			Offered:          projectedOffered,
			ProjectedSchemas: projectedSchemas,
		})
	}
	if err != nil {
		return "", fmt.Errorf("new prompt reader for board (%s, worker=%t): %w", surfaceID, isWorker, err)
	}
	fixedNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var repo api.RepoBrief
	switch workload {
	case "worker_fanout":
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   3,
			Layout:      api.RepoLayout{Files: []string{"worker_a.go", "worker_b.go", "worker_c.go"}},
			GeneratedAt: fixedNow,
		}
	case "review_short":
		// host_48cell_matrix_test.go: 37 modules + AGENTS.md + docs/AGENTS.md = 39 files.
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   39,
			Layout:      api.RepoLayout{TopLevel: []string{"docs/", "pkg/"}},
			GeneratedAt: fixedNow,
		}
	case "restart_mid_session":
		// host_48cell_matrix_test.go: restart harness writes 297 modules in pkg/ (no AGENTS.md).
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   297,
			Layout:      api.RepoLayout{TopLevel: []string{"pkg/"}},
			GeneratedAt: fixedNow,
		}
	default:
		// implementation_long: 297 modules + AGENTS.md + docs/AGENTS.md = 299 files.
		repo = api.RepoBrief{
			Languages:   []string{"Go"},
			FileCount:   299,
			Layout:      api.RepoLayout{TopLevel: []string{"docs/", "pkg/"}},
			GeneratedAt: fixedNow,
		}
	}
	// Pin host facts deterministically to the Linux capture provenance
	// (linux/amd64, go 1.27.5) rather than probing runtime.GOOS/GOARCH or PATH
	// on the replay host.
	hostSlice := &api.BoardHostSlice{
		OS:              "linux",
		Arch:            "amd64",
		ExecutionTarget: api.ExecutionTargetLocal,
		Shell:           true,
		Toolchains:      []string{"go 1.27.5"},
	}
	// host_48cell_matrix_test.go runs in a temp workspace with no .git directory,
	// so packboard populates Git with Available=false (orientation.go:551-560).
	snap := api.BoardSnapshot{
		Repo:        repo,
		Host:        hostSlice,
		Git:         &api.BoardGitSlice{Available: false},
		DetailLevel: api.BoardDetailLevelCompact,
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	if isWorker {
		block, rErr := inject.RenderWorkerBoardInject(
			context.Background(), renderer, reader, synthSessionID, snap, packboard.InjectScopeFull, true, false, fixedNow,
		)
		if rErr != nil {
			return "", fmt.Errorf("render worker board inject (%s): %w", workload, rErr)
		}
		return block, nil
	}
	block, rErr := inject.RenderBoardOrientationInject(
		context.Background(), renderer, reader, synthSessionID, snap, packboard.InjectScopeFull, false, true, fixedNow,
	)
	if rErr != nil {
		return "", fmt.Errorf("render coordinator board inject (%s/%s): %w", workload, surfaceID, rErr)
	}
	return block, nil
}

// pc11RenderActiveWorkflowInject renders the ambient Build workflow inject
// emitted by turn_orientation.go:38-57 on every Build-posture coordinator turn
// (implementation_long and worker_fanout auto-bind packs/painted-wolf/implement/
// workflows/implement/workflow.yaml at phase "work" after boot board orientation).
// Ask-mode sessions (review_short, restart_mid_session) have WorkflowID == ""
// and do not emit this block.
func pc11RenderActiveWorkflowInject(workload, surfaceID string, offered []string) (string, error) {
	const synthSessionID = "00000000-0000-4000-8000-000000000043"
	const synthRunID = "00000000-0000-4000-8000-000000000044"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return "", fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	toolProfiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return "", fmt.Errorf("load tool profiles: %w", err)
	}
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return "", fmt.Errorf("compile surface plan %s: %w", surfaceID, err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   offered,
	})
	if err != nil {
		return "", fmt.Errorf("new prompt reader for active workflow (%s): %w", surfaceID, err)
	}
	hints, err := guidance.LoadHintConfigStock()
	if err != nil {
		return "", fmt.Errorf("load stock hint config for active workflow: %w", err)
	}
	// workflow.yaml declares coordinator + the 6 ambient worker agents;
	// ResolveAgentRoster places coordinator in Excluded (NOT_A_WORKER).
	declaredAgents := append([]string{"coordinator"}, spawn.AmbientAllowedAgents()...)
	roster := inject.ResolveAgentRoster(surfaceID, declaredAgents, 1, false, true)
	// workflow.yaml sets surface_profile: implement; work is a known workflow phase
	// (run_context.go:24-35), so WorkflowInvestigateEligible=true prevents emitting
	// the phantom WORKFLOW_SESSION_COMPOSE_REQUIRED hint.
	investigateEligible := true
	runCtx := api.CoordinatorRunContext{
		WorkflowID:                  "implement",
		WorkflowVersion:             "1.0.0",
		RunID:                       synthRunID,
		RunStatus:                   "running",
		CurrentPhase:                "work",
		SurfaceProfile:              "implement",
		WorkflowInvestigateEligible: &investigateEligible,
		AllowedAgents:               declaredAgents,
		Request: &api.WorkflowRequestState{
			Status:   "resolved",
			Text:     host48FirstPrompt(workload),
			Source:   "explicit",
			Sequence: 1,
		},
	}
	frame := inject.CoordinatorTurnFrame{
		RunContext: runCtx,
		Runtime: inject.WorkflowRuntimeSnapshot{
			Phases: []inject.WorkflowPhaseRow{
				{ID: "boot", CompleteWhen: "gates_satisfied", Next: "work"},
				{
					ID:           "work",
					CompleteWhen: "gates_satisfied",
					Gates:        []inject.WorkflowGateState{{ID: "worker_cycle_ready", Dormant: true}},
					Next:         "work",
				},
			},
			PhaseExit: &inject.PhaseExitView{
				Kind:         "gates_satisfied",
				CompleteWhen: "gates_satisfied",
				DormantGates: []string{"worker_cycle_ready"},
			},
		},
		Roster: &roster,
	}
	hintCodes := surface.StaticWorkflowHintCodes(runCtx, false)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block, err := inject.RenderActiveWorkflowInject(
		context.Background(), renderer, reader, synthSessionID, frame, hints, hintCodes, nil,
	)
	if err != nil {
		return "", fmt.Errorf("render active-workflow inject (%s): %w", surfaceID, err)
	}
	return block, nil
}

// measurePC11ExecutableScriptedSources counts actual rendered shipped prompts,
// active tool JSON schemas from toolschema.LoadBundled() filtered by
// coordinator-surfaces.yaml and explore_readonly.yaml, deterministic
// host_48cell_matrix_test.go occurrence payloads, and shipped volatile-tail
// guidance templates — zero candidate capture reading and zero invented padding.
func measurePC11ExecutableScriptedSources(
	workload, windowMode, routeKind string,
	cfg ConfigBudgetSnapshot,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (pc11ExecutableSourceCounts, error) {
	askPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "observe_investigate", "agents/coordinator-surface-ask.md",
		[]string{"agents/coordinator-mode-observe-investigate.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	buildPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	parkPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_park", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-park.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	overlayPromotePromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_overlay_promote", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-overlay-promote.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	synthPromptTokens, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_synthesis", "agents/coordinator-surface-synthesis.md",
		[]string{"agents/coordinator-mode-implement-synthesis.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	workerPromptTokens, err := pc11CountShippedFiles(counter,
		"packs/painted-wolf/recon-pack/agents/prompts/repo-researcher.md",
		"packs/painted-wolf/platform/agents/prompts/_shell.md",
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	catalog, err := toolschema.LoadBundled()
	if err != nil {
		return pc11ExecutableSourceCounts{}, fmt.Errorf("load bundled tool schemas: %w", err)
	}
	askTools, buildTools, parkTools, workerTools, err := pc11LoadActiveToolLists()
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	askToolTok, askFitToolTok, askOAIDelta, err := pc11CountProjectedToolSchemas(catalog, counter, askTools, true)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	buildToolTok, buildFitToolTok, buildOAIDelta, err := pc11CountProjectedToolSchemas(catalog, counter, buildTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	buildPlusTaskTools := append(append([]string(nil), buildTools...), "task")
	buildPlusTaskTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, buildPlusTaskTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	parkToolTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, parkTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	overlayPromoteTools, err := pc11LoadSurfaceFloorTools("implement_overlay_promote")
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	overlayPromoteToolTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, overlayPromoteTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	synthTools, err := pc11LoadSurfaceFloorTools("implement_synthesis")
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	synthToolTok, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, synthTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	workerToolTok, _, _, err := pc11CountProjectedToolSchemasForProfile(catalog, counter, "explore_readonly", workerTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	renderedRootAgentsMD := ""
	renderedAgentsMDIndex := ""
	if workload == "review_short" || workload == "implementation_long" {
		renderedRootAgentsMD, err = pc11RenderRootAgentsMD()
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedAgentsMDIndex, err = pc11RenderAgentsMDIndex()
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	renderedTurnStatePending := ""
	renderedTurnStateFanoutAck := ""
	renderedTurnStateFanoutSynth := ""
	renderedTurnStateDone := ""
	if workload == "implementation_long" || workload == "worker_fanout" {
		renderedTurnStatePending, err = pc11RenderProgressTurnState(progress.ProgressStatePending)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedTurnStateDone, err = pc11RenderProgressTurnState(progress.ProgressStateDone)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		if workload == "worker_fanout" {
			deliveredWorkers := []map[string]any{
				{"name": "worker-a", "agent": orchestration.ProfileRepoResearcher, "state": "delivered", "about": "Inspect worker_a.go and report WorkerAnchorA.", "result_handle": "00000000-0000-4000-8000-000000000091", "result_disposition": "complete", "read": []string{"worker_a.go"}},
				{"name": "worker-b", "agent": orchestration.ProfileRepoResearcher, "state": "delivered", "about": "Inspect worker_b.go and report WorkerAnchorB.", "result_handle": "00000000-0000-4000-8000-000000000092", "result_disposition": "complete", "read": []string{"worker_b.go"}},
				{"name": "worker-c", "agent": orchestration.ProfileRepoResearcher, "state": "delivered", "about": "Inspect worker_c.go and report WorkerAnchorC.", "result_handle": "00000000-0000-4000-8000-000000000093", "result_disposition": "complete", "read": []string{"worker_c.go"}},
			}
			renderedTurnStateFanoutAck, err = pc11RenderTurnStateForSurface("implement_overlay_promote", progress.ProgressStatePending, []progress.UnaccountedResult{
				{Handle: "00000000-0000-4000-8000-000000000091", Worker: "worker-a", Summary: "Inspected worker_a.go and verified WorkerAnchorA."},
				{Handle: "00000000-0000-4000-8000-000000000092", Worker: "worker-b", Summary: "Inspected worker_b.go and verified WorkerAnchorB."},
				{Handle: "00000000-0000-4000-8000-000000000093", Worker: "worker-c", Summary: "Inspected worker_c.go and verified WorkerAnchorC."},
			}, deliveredWorkers)
			if err != nil {
				return pc11ExecutableSourceCounts{}, err
			}
			idleWorkers := []map[string]any{
				{"name": "worker-a", "agent": orchestration.ProfileRepoResearcher, "state": "idle", "about": "Inspect worker_a.go and report WorkerAnchorA.", "read": []string{"worker_a.go"}},
				{"name": "worker-b", "agent": orchestration.ProfileRepoResearcher, "state": "idle", "about": "Inspect worker_b.go and report WorkerAnchorB.", "read": []string{"worker_b.go"}},
				{"name": "worker-c", "agent": orchestration.ProfileRepoResearcher, "state": "idle", "about": "Inspect worker_c.go and report WorkerAnchorC.", "read": []string{"worker_c.go"}},
			}
			// On step 5 (implement_synthesis), progress_receipt.go:44 suppresses the
			// progress snapshot after update_progress, while turn-state.md still
			// renders the 3 idle workers in the host roster.
			renderedTurnStateFanoutSynth, err = pc11RenderTurnStateForSurface("implement_synthesis", "", nil, idleWorkers)
			if err != nil {
				return pc11ExecutableSourceCounts{}, err
			}
		}
	}

	occ, err := measurePC11ScriptedOccurrences(workload, windowMode, routeKind, renderedRootAgentsMD, cfg.ChunkTokenThreshold, counter)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	// Route-specific AGENTS.md standing placement (no double-counting):
	// On automatic_prefix (OpenAI), preHistoryPolicies is serialized as a
	// role=system message counted in standing; on direct_claude (Anthropic), it
	// sits in messages[0] under the 5m history breakpoint (counted in occ.firstUserPrompt).
	// Only root AGENTS.md applies unless docs/ is reached.
	preHistoryAgentsMDTokens := 0
	if renderedRootAgentsMD != "" {
		preHistoryAgentsMDTokens, err = counter.Count(renderedRootAgentsMD)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	standingAgentsMDTokens := 0
	if routeKind == "automatic_prefix" {
		standingAgentsMDTokens = preHistoryAgentsMDTokens
	}
	agentsMDIndexTokens := 0
	if renderedAgentsMDIndex != "" {
		agentsMDIndexTokens, err = counter.Count(renderedAgentsMDIndex)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStatePendingTokens := 0
	if renderedTurnStatePending != "" {
		turnStatePendingTokens, err = counter.Count(renderedTurnStatePending)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStateFanoutAckTokens := 0
	if renderedTurnStateFanoutAck != "" {
		turnStateFanoutAckTokens, err = counter.Count(renderedTurnStateFanoutAck)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStateFanoutSynthTokens := 0
	if renderedTurnStateFanoutSynth != "" {
		turnStateFanoutSynthTokens, err = counter.Count(renderedTurnStateFanoutSynth)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	turnStateDoneTokens := 0
	if renderedTurnStateDone != "" {
		turnStateDoneTokens, err = counter.Count(renderedTurnStateDone)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}

	// execution_state.go:12,49 returns empty (0 tokens) for workers (!coordinator)
	// and for coordinator turns with zero rejected operations and no recovery.
	// pre_history_injects.go:285-286 re-emits turn.BoardBlock (rendered via
	// RenderBoardOrientationInject) on every coordinator iteration; board_inject.go:262
	// emits RenderWorkerBoardInject on every worker turn.
	// turn_orientation.go:80-88 appends RenderImplementSpawnInject ONLY when task
	// is offered (worker_fanout steps 2..4 after request_tools("task")).
	isBuild := workload == "implementation_long" || workload == "worker_fanout"
	coordSurfaceID := "observe_investigate"
	coordOffered := askTools
	if isBuild {
		coordSurfaceID = "implement_investigate"
		coordOffered = buildTools
	}
	renderedCoordBoard, err := pc11RenderBoardOrientationInject(workload, coordSurfaceID, false, coordOffered)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	coordBoardTok, err := counter.Count(renderedCoordBoard)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	workerBoardTok := 0
	workerRoundTok := 0
	if workload == "worker_fanout" {
		renderedWorkerBoard, wErr := pc11RenderBoardOrientationInject(workload, "", true, workerTools)
		if wErr != nil {
			return pc11ExecutableSourceCounts{}, wErr
		}
		workerBoardTok, err = counter.Count(renderedWorkerBoard)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		workerRoundTok, err = pc11CountWorkerRoundInject(counter)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	var renderedActiveWorkflow string
	if isBuild {
		renderedActiveWorkflow, err = pc11RenderActiveWorkflowInject(workload, coordSurfaceID, coordOffered)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	activeWorkflowTok := 0
	if renderedActiveWorkflow != "" {
		activeWorkflowTok, err = counter.Count(renderedActiveWorkflow)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	var renderedSpawnInject string
	var renderedFanoutP4Board, renderedFanoutP4Workflow, renderedFanoutP4Spawn string
	var renderedFanoutP5Board, renderedFanoutP5Workflow string
	if workload == "worker_fanout" {
		renderedSpawnInject, err = pc11RenderImplementSpawnInject("implement_investigate", buildPlusTaskTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP4Board, err = pc11RenderBoardOrientationInject(workload, "implement_overlay_promote", false, overlayPromoteTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP4Workflow, err = pc11RenderActiveWorkflowInject(workload, "implement_overlay_promote", overlayPromoteTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP4Spawn, err = pc11RenderImplementSpawnInject("implement_overlay_promote", overlayPromoteTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP5Board, err = pc11RenderBoardOrientationInject(workload, "implement_synthesis", false, synthTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
		renderedFanoutP5Workflow, err = pc11RenderActiveWorkflowInject(workload, "implement_synthesis", synthTools)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	spawnInjectTok := 0
	if renderedSpawnInject != "" {
		spawnInjectTok, err = counter.Count(renderedSpawnInject)
		if err != nil {
			return pc11ExecutableSourceCounts{}, err
		}
	}
	volatileFanoutP4 := 0
	volatileFanoutP5 := 0
	if workload == "worker_fanout" {
		for _, blk := range []string{renderedFanoutP4Board, renderedFanoutP4Workflow, renderedFanoutP4Spawn} {
			if blk != "" {
				n, cErr := counter.Count(blk)
				if cErr != nil {
					return pc11ExecutableSourceCounts{}, cErr
				}
				volatileFanoutP4 += n
			}
		}
		for _, blk := range []string{renderedFanoutP5Board, renderedFanoutP5Workflow} {
			if blk != "" {
				n, cErr := counter.Count(blk)
				if cErr != nil {
					return pc11ExecutableSourceCounts{}, cErr
				}
				volatileFanoutP5 += n
			}
		}
	}
	threeWorkerRowsTok, err := counter.Count(
		"- worker-a (repo-researcher): running — Inspect worker_a.go and report WorkerAnchorA.\n" +
			"- worker-b (repo-researcher): running — Inspect worker_b.go and report WorkerAnchorB.\n" +
			"- worker-c (repo-researcher): running — Inspect worker_c.go and report WorkerAnchorC.\n",
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	// Standing prefix (1h breakpoint) ends BEFORE pre-history AGENTS.md
	// (assembly/engine.go:290-303), so AGENTS.md is counted strictly in step 1
	// history (messages[0]) and never double-counted in standing.
	minEligible := profile.Bounds.MinEligible
	coordPrompt := askPromptTokens + agentsMDIndexTokens
	coordTools := askToolTok
	coordFitTools := askFitToolTok
	oaiToolsDelta := askOAIDelta
	volatileBase := coordBoardTok + activeWorkflowTok
	if isBuild {
		coordPrompt = buildPromptTokens + agentsMDIndexTokens
		coordTools = buildToolTok
		coordFitTools = buildFitToolTok
		oaiToolsDelta = buildOAIDelta
	}

	coordDriver := coordPrompt + standingAgentsMDTokens + coordTools
	coordMin := max(minEligible, coordPrompt+standingAgentsMDTokens)
	workerMin := max(minEligible, workerPromptTokens+workerToolTok)

	workerLegTok, err := pc11CountWorkerLegInject(counter, workerTools)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	// Host-estimated (tokenest.EstimateDefault) frame components kept strictly
	// separate from simulator billing counter so changing billing units never
	// shifts foreground-fit or background-compaction boundaries.
	hostEst := pc11HostEstimateCounter()
	fitAskPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "observe_investigate", "agents/coordinator-surface-ask.md",
		[]string{"agents/coordinator-mode-observe-investigate.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitBuildPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitParkPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_park", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-park.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitOverlayPromotePrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_overlay_promote", "agents/coordinator-surface-build.md",
		[]string{"agents/coordinator-mode-implement-overlay-promote.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitSynthPrompt, err := pc11RenderCoordinatorStandingPrompt(
		hostEst, "implement_synthesis", "agents/coordinator-surface-synthesis.md",
		[]string{"agents/coordinator-mode-implement-synthesis.md", "agents/coordinator-mode-running.md"},
	)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitPreHistoryAgentsMD := 0
	if renderedRootAgentsMD != "" {
		fitPreHistoryAgentsMD = tokenest.EstimateDefault(renderedRootAgentsMD)
	}
	fitAgentsMDIndex := 0
	if renderedAgentsMDIndex != "" {
		fitAgentsMDIndex = tokenest.EstimateDefault(renderedAgentsMDIndex)
	}
	fitTurnStatePending := 0
	if renderedTurnStatePending != "" {
		fitTurnStatePending = tokenest.EstimateDefault(renderedTurnStatePending)
	}
	fitTurnStateFanoutAck := 0
	if renderedTurnStateFanoutAck != "" {
		fitTurnStateFanoutAck = tokenest.EstimateDefault(renderedTurnStateFanoutAck)
	}
	fitTurnStateFanoutSynth := 0
	if renderedTurnStateFanoutSynth != "" {
		fitTurnStateFanoutSynth = tokenest.EstimateDefault(renderedTurnStateFanoutSynth)
	}
	fitTurnStateDone := 0
	if renderedTurnStateDone != "" {
		fitTurnStateDone = tokenest.EstimateDefault(renderedTurnStateDone)
	}
	fitCoordBoard := tokenest.EstimateDefault(renderedCoordBoard)
	fitActiveWorkflow := 0
	if renderedActiveWorkflow != "" {
		fitActiveWorkflow = tokenest.EstimateDefault(renderedActiveWorkflow)
	}
	fitSpawnInject := 0
	if renderedSpawnInject != "" {
		fitSpawnInject = tokenest.EstimateDefault(renderedSpawnInject)
	}
	fitThreeWorkerRows := tokenest.EstimateDefault(
		"- worker-a (repo-researcher): running — Inspect worker_a.go and report WorkerAnchorA.\n" +
			"- worker-b (repo-researcher): running — Inspect worker_b.go and report WorkerAnchorB.\n" +
			"- worker-c (repo-researcher): running — Inspect worker_c.go and report WorkerAnchorC.\n",
	)
	_, fitBuildPlusTaskTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, buildPlusTaskTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	_, fitParkToolTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, parkTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	_, fitOverlayPromoteToolTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, overlayPromoteTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	_, fitSynthToolTok, _, err := pc11CountProjectedToolSchemas(catalog, hostEst, synthTools, false)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}
	fitVolatileFanoutP4 := tokenest.EstimateDefault(renderedFanoutP4Board) + tokenest.EstimateDefault(renderedFanoutP4Workflow) + tokenest.EstimateDefault(renderedFanoutP4Spawn)
	fitVolatileFanoutP5 := tokenest.EstimateDefault(renderedFanoutP5Board) + tokenest.EstimateDefault(renderedFanoutP5Workflow)
	fitStandingPrompt := fitAskPrompt + fitAgentsMDIndex
	fitVolatileBase := fitCoordBoard + fitActiveWorkflow
	if isBuild {
		fitStandingPrompt = fitBuildPrompt + fitAgentsMDIndex
	}
	hostEstOcc, err := measurePC11ScriptedOccurrences(workload, windowMode, routeKind, renderedRootAgentsMD, cfg.ChunkTokenThreshold, hostEst)
	if err != nil {
		return pc11ExecutableSourceCounts{}, err
	}

	return pc11ExecutableSourceCounts{
		coordStandingMin:         coordMin,
		coordStandingDriver:      coordDriver,
		coordStandingPromptOnly:  coordPrompt,
		coordStandingToolsOnly:   coordTools,
		coordFitToolsOnly:        coordFitTools,
		fitStandingPromptOnly:    fitStandingPrompt,
		fitPreHistoryAgentsMD:    fitPreHistoryAgentsMD,
		fitVolatileTailBase:      fitVolatileBase,
		fitVolatileTailFanoutP2:  fitVolatileBase + fitSpawnInject,
		fitVolatileTailWorkers:   fitVolatileBase + fitSpawnInject + fitThreeWorkerRows,
		fitVolatileTailFanoutP4:  fitVolatileFanoutP4,
		fitVolatileTailFanoutP5:  fitVolatileFanoutP5,
		fitTurnStatePending:      fitTurnStatePending,
		fitTurnStateFanoutAck:    fitTurnStateFanoutAck,
		fitTurnStateFanoutSynth:  fitTurnStateFanoutSynth,
		fitTurnStateDone:         fitTurnStateDone,
		fitFanoutPhase2Driver:    fitBuildPrompt + fitPreHistoryAgentsMD + fitBuildPlusTaskTok,
		fitFanoutPhase3Driver:    fitParkPrompt + fitPreHistoryAgentsMD + fitParkToolTok,
		fitFanoutPhase4Driver:    fitOverlayPromotePrompt + fitPreHistoryAgentsMD + fitOverlayPromoteToolTok,
		fitFanoutPhase5Driver:    fitSynthPrompt + fitPreHistoryAgentsMD + fitSynthToolTok,
		openaiToolsWrapperDelta:  oaiToolsDelta,
		preHistoryAgentsMDTokens: preHistoryAgentsMDTokens,
		fanoutPhase2Driver:       buildPromptTokens + standingAgentsMDTokens + buildPlusTaskTok,
		fanoutPhase3Driver:       parkPromptTokens + standingAgentsMDTokens + parkToolTok,
		fanoutPhase3Min:          max(minEligible, parkPromptTokens+standingAgentsMDTokens),
		fanoutPhase4Driver:       overlayPromotePromptTokens + standingAgentsMDTokens + overlayPromoteToolTok,
		fanoutPhase4Min:          max(minEligible, overlayPromotePromptTokens+standingAgentsMDTokens),
		fanoutPhase5Driver:       synthPromptTokens + standingAgentsMDTokens + synthToolTok,
		fanoutPhase5Min:          max(minEligible, synthPromptTokens+standingAgentsMDTokens),
		workerStandingMin:        workerMin,
		occ:                      occ,
		hostEstOcc:               hostEstOcc,
		volatileTailBase:         volatileBase,
		volatileTailFanoutP2:     volatileBase + spawnInjectTok,
		volatileTailWorkers:      volatileBase + spawnInjectTok + threeWorkerRowsTok,
		volatileTailFanoutP4:     volatileFanoutP4,
		volatileTailFanoutP5:     volatileFanoutP5,
		turnStatePending:         turnStatePendingTokens,
		turnStateFanoutAck:       turnStateFanoutAckTokens,
		turnStateFanoutSynth:     turnStateFanoutSynthTokens,
		turnStateDone:            turnStateDoneTokens,
		workerVolatileTail:       workerRoundTok + workerLegTok + workerBoardTok,
	}, nil
}

// pc11CountWorkerLegInject renders the real worker-leg volatile tail inject
// appended by assembly/engine.go:336 on every worker turn.
func pc11CountWorkerLegInject(counter promptcachesim.UnitCounter, workerTools []string) (int, error) {
	const synthWorkerSessionID = "00000000-0000-4000-8000-000000000033"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	stockCatalog, err := pc11ResolveStockCatalog()
	if err != nil {
		return 0, err
	}
	reader, err := prompts.DeclaredReader(stockCatalog, orchestration.ProfileRepoResearcher)
	if err != nil {
		return 0, fmt.Errorf("declared reader for worker-leg inject: %w", err)
	}
	legCtx := inject.BuildWorkerPromptContext(inject.WorkerLegContext{
		LegID:     "worker-a",
		AgentType: orchestration.ProfileRepoResearcher,
		PhaseID:   "implement_investigate",
		LegTools:  workerTools,
	})
	block, err := inject.RenderWorkerLegInject(context.Background(), renderer, reader, synthWorkerSessionID, legCtx)
	if err != nil {
		return 0, fmt.Errorf("render worker-leg inject: %w", err)
	}
	if strings.TrimSpace(block) == "" {
		return 0, fmt.Errorf("render worker-leg inject returned empty block")
	}
	return counter.Count(block)
}

// pc11CountWorkerRoundInject renders the real worker-round volatile tail block
// emitted before board and worker-leg injects on every worker turn
// (pre_history_injects.go:165-169, worker_messages.go:63-82).
func pc11CountWorkerRoundInject(counter promptcachesim.UnitCounter) (int, error) {
	const synthWorkerSessionID = "00000000-0000-4000-8000-000000000033"
	root := configlayout.FindModuleRoot()
	if root == "" {
		return 0, fmt.Errorf("configlayout.FindModuleRoot returned empty")
	}
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	renderer := prompts.NewInjectRenderer(engine)
	block := inject.RenderWorkerRoundBlock(context.Background(), renderer, synthWorkerSessionID, inject.WorkerRoundFrame{
		Ordinal: 1,
		Charter: pc11ScriptedWorkerCharter(),
	})
	content := strings.TrimSpace(block.Header + "\n\n" + block.Messages)
	if block.Header == "" || content == "" {
		return 0, fmt.Errorf("render worker-round inject returned empty block")
	}
	return counter.Count(content)
}

func pc11ModReadHandleSeq(workload string, step int) int {
	cmdSeq := step - 1
	if workload == "restart_mid_session" && step > 151 {
		cmdSeq = step - 2
	}
	return cmdSeq
}

func pc11SelectModReadCap(workload string, step int, occ pc11ScriptedOccurrenceSizes) int {
	seq := pc11ModReadHandleSeq(workload, step)
	if seq >= 100 && occ.catModTurnCap3 > 0 {
		return occ.catModTurnCap3
	}
	if seq >= 10 && occ.catModTurnCap2 > 0 {
		return occ.catModTurnCap2
	}
	return occ.catModTurnCap
}

func pc11SelectModReadBinding(workload string, step int, occ pc11ScriptedOccurrenceSizes) int {
	seq := pc11ModReadHandleSeq(workload, step)
	if seq >= 100 && occ.catModTurnBinding3 > 0 {
		return occ.catModTurnBinding3
	}
	if seq >= 10 && occ.catModTurnBinding2 > 0 {
		return occ.catModTurnBinding2
	}
	return occ.catModTurnBinding
}

func pc11SelectModReadFitBinding(workload string, step int, occ pc11ScriptedOccurrenceSizes) int {
	seq := pc11ModReadHandleSeq(workload, step)
	if seq >= 100 && occ.catModTurnFitBinding3 > 0 {
		return occ.catModTurnFitBinding3
	}
	if seq >= 10 && occ.catModTurnFitBinding2 > 0 {
		return occ.catModTurnFitBinding2
	}
	return occ.catModTurnFitBinding
}

func pc11ScriptedCoordinatorTurnTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) (histCap, histMin int) {
	if step == 1 {
		return occ.firstUserPrompt, occ.firstUserPrompt
	}
	switch workload {
	case "worker_fanout":
		switch step {
		case 2:
			return occ.requestToolsTask, occ.requestToolsTask
		case 3:
			return occ.fanoutDispatch3, occ.fanoutDispatch3
		case 4:
			return occ.fanoutWaitWake, occ.fanoutWaitWake
		default:
			if occ.fanoutUpdateProgress > 0 {
				return occ.fanoutUpdateProgress, occ.fanoutUpdateProgress
			}
			return occ.updateProgress, occ.updateProgress
		}
	case "implementation_long":
		switch step {
		case 2:
			return occ.catModFirstCap, occ.catModFirstMin
		case totalCoord - 3:
			return occ.writeImplTurn, occ.writeImplTurn
		case totalCoord - 2:
			return occ.updateProgress, occ.updateProgress
		case totalCoord - 1:
			return occ.recallIndexTurn, occ.recallIndexTurn
		case totalCoord:
			return occ.recallRecordTurn, occ.recallRecordTurn
		default:
			return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
		}
	case "restart_mid_session":
		switch step {
		case 2:
			return occ.catModFirstCap, occ.catModFirstMin
		case 151:
			return occ.restartBoot2Turn, occ.restartBoot2Turn
		case totalCoord - 1:
			return occ.recallIndexTurn, occ.recallIndexTurn
		case totalCoord:
			return occ.recallRecordTurn, occ.recallRecordTurn
		default:
			return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
		}
	default: // review_short
		switch step {
		case 2:
			return occ.catModFirstCap, occ.catModFirstMin
		case totalCoord - 1:
			return occ.recallIndexTurn, occ.recallIndexTurn
		case totalCoord:
			return occ.recallRecordTurn, occ.recallRecordTurn
		default:
			return pc11SelectModReadCap(workload, step, occ), occ.catModTurnMin
		}
	}
}

// pc11ScriptedCoordinatorTurnBindingTokens returns the canonical
// compaction.EstimateMessagesTokens size for coordinator step `step` (unprojected
// stored api.Message rows, excluding pre-history AGENTS.md which lives in
// projection.frame on both routes).
func pc11ScriptedCoordinatorTurnBindingTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	if step == 1 {
		return occ.firstUserPromptBinding
	}
	switch workload {
	case "implementation_long":
		switch step {
		case 2:
			return occ.catModFirstBinding
		case totalCoord - 3:
			return occ.writeImplBinding
		case totalCoord - 2, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadBinding(workload, step, occ)
		}
	case "restart_mid_session":
		switch step {
		case 2:
			return occ.catModFirstBinding
		case 151, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadBinding(workload, step, occ)
		}
	case "review_short":
		switch step {
		case 2:
			return occ.catModFirstBinding
		case totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadBinding(workload, step, occ)
		}
	default:
		capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
		return capTok
	}
}

// pc11ScriptedCoordinatorTurnFitBindingTokens returns the publisher-projected
// compaction.EstimateMessagesTokens size for coordinator step `step` (matching
// assembly/engine.go:352 -> request_fit.go:103, excluding pre-history AGENTS.md).
func pc11ScriptedCoordinatorTurnFitBindingTokens(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	if step == 1 {
		return occ.firstUserPromptBinding
	}
	switch workload {
	case "implementation_long":
		switch step {
		case 2:
			return occ.catModFirstFitBinding
		case totalCoord - 3:
			return occ.writeImplFitBinding
		case totalCoord - 2, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadFitBinding(workload, step, occ)
		}
	case "restart_mid_session":
		switch step {
		case 2:
			return occ.catModFirstFitBinding
		case 151, totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadFitBinding(workload, step, occ)
		}
	case "review_short":
		switch step {
		case 2:
			return occ.catModFirstFitBinding
		case totalCoord - 1, totalCoord:
			capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
			return capTok
		default:
			return pc11SelectModReadFitBinding(workload, step, occ)
		}
	default:
		capTok, _ := pc11ScriptedCoordinatorTurnTokens(workload, step, totalCoord, occ)
		return capTok
	}
}

// pc11ScriptedCoordinatorTurnOAIToolExtra returns the exact per-tool OpenAI
// wire tool_call JSON framing delta (wire_openai.go:183-190) for the tool
// call(s) arriving at coordinator step `step`: 0 for opener (step 1) and
// restart Boot 2 (step 151), per-tool measured deltas for request_tools,
// 3x parallel task dispatch, update_progress, write command, recall index/record,
// and command reads.
func pc11ScriptedCoordinatorTurnOAIToolExtra(workload string, step, totalCoord int, occ pc11ScriptedOccurrenceSizes) int {
	if step <= 1 {
		return 0
	}
	switch workload {
	case "worker_fanout":
		switch step {
		case 2:
			if occ.openaiRequestToolsDelta > 0 {
				return occ.openaiRequestToolsDelta
			}
			return occ.openaiToolCallDelta
		case 3:
			if occ.openaiFanoutDispatch3Delta > 0 {
				return occ.openaiFanoutDispatch3Delta
			}
			return 3 * occ.openaiToolCallDelta
		case 4:
			if occ.openaiWaitDelta > 0 {
				return occ.openaiWaitDelta
			}
			return occ.openaiToolCallDelta
		default:
			if occ.openaiFanoutUpdProgDelta > 0 {
				return occ.openaiFanoutUpdProgDelta
			}
			if occ.openaiUpdateProgressDelta > 0 {
				return occ.openaiUpdateProgressDelta
			}
			return occ.openaiToolCallDelta
		}
	case "implementation_long":
		switch step {
		case totalCoord - 3:
			if occ.openaiWriteImplDelta > 0 {
				return occ.openaiWriteImplDelta
			}
		case totalCoord - 2:
			if occ.openaiUpdateProgressDelta > 0 {
				return occ.openaiUpdateProgressDelta
			}
		case totalCoord - 1:
			if occ.openaiRecallIndexDelta > 0 {
				return occ.openaiRecallIndexDelta
			}
		case totalCoord:
			if occ.openaiRecallRecordDelta > 0 {
				return occ.openaiRecallRecordDelta
			}
		}
		return occ.openaiToolCallDelta
	case "restart_mid_session":
		switch step {
		case 151:
			return 0
		case totalCoord - 1:
			if occ.openaiRecallIndexDelta > 0 {
				return occ.openaiRecallIndexDelta
			}
		case totalCoord:
			if occ.openaiRecallRecordDelta > 0 {
				return occ.openaiRecallRecordDelta
			}
		}
		return occ.openaiToolCallDelta
	default: // review_short
		switch step {
		case totalCoord - 1:
			if occ.openaiRecallIndexDelta > 0 {
				return occ.openaiRecallIndexDelta
			}
		case totalCoord:
			if occ.openaiRecallRecordDelta > 0 {
				return occ.openaiRecallRecordDelta
			}
		}
		return occ.openaiToolCallDelta
	}
}

// pc11ScriptedCoordinatorTurnReqEstTCDelta computes the exact
// modelcall.EstimateRequestInput (request_budget.go:44-60) marshaled ToolCalls
// JSON overhead over compaction.EstimateMessagesTokens for each scripted
// coordinator turn's actual tool call(s) and wire call-ID shape.
// pc11ScriptedWriteImplArgsJSON marshals the scripted implementation_long write
// command arguments through encoding/json.Marshal (matching anthropic_wire.go,
// openai.go, and compaction/tokens.go:154), which HTML-escapes '>' as '\u003e'.
func pc11ScriptedWriteImplArgsJSON(windowMode string) (string, error) {
	writeCmd := fmt.Sprintf("printf 'package h48pkg\\n// applied %s\\n' > pkg/impl_applied.go", windowMode)
	raw, err := json.Marshal(map[string]any{"command": writeCmd})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode string, step, totalCoord, modIdx int) []api.ToolCall {
	if step <= 1 || (workload == "restart_mid_session" && step == 151) {
		return nil
	}
	const (
		synthHostCallID  = "call_00000001"
		synthRecallMsgID = "00000000-0000-4000-8000-000000000001"
	)
	n := step - 1
	switch workload {
	case "worker_fanout":
		switch step {
		case 2:
			return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_load_task", Name: "request_tools", Args: map[string]any{"need": "task"}}}
		case 3:
			taskA := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_a.go and report WorkerAnchorA.")
			taskA["name"] = "worker-a"
			taskB := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_b.go and report WorkerAnchorB.")
			taskB["name"] = "worker-b"
			taskC := wiring.TaskToolArgs(orchestration.ProfileRepoResearcher, "Inspect worker_c.go and report WorkerAnchorC.")
			taskC["name"] = "worker-c"
			return []api.ToolCall{
				{ID: "call_00000001", WireID: "call_wf_a", Name: "task", Args: taskA},
				{ID: "call_00000002", WireID: "call_wf_b", Name: "task", Args: taskB},
				{ID: "call_00000003", WireID: "call_wf_c", Name: "task", Args: taskC},
			}
		case 4:
			return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_wait_workers", Name: "wait", Args: map[string]any{
				"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			}}}
		default:
			return []api.ToolCall{{ID: synthHostCallID, WireID: "call_wf_progress_done", Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
				"acknowledge_results": []string{
					"00000000-0000-4000-8000-000000000091",
					"00000000-0000-4000-8000-000000000092",
					"00000000-0000-4000-8000-000000000093",
				},
			}}}
		}
	case "implementation_long":
		switch step {
		case totalCoord - 3:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_write_%03d", n), Name: "command", Args: map[string]any{
				"command": fmt.Sprintf("printf 'package h48pkg\\n// applied %s\\n' > pkg/impl_applied.go", windowMode),
			}}}
		case totalCoord - 2:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_progress_%03d", n), Name: "update_progress", Args: map[string]any{
				"update": []any{map[string]any{"id": "p1", "state": "done"}},
			}}}
		case totalCoord - 1:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_idx_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "search": "H48Anchor001"},
			}}}
		case totalCoord:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_body_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": int64(8), "format": "record", "body_runes": 4096},
			}}}
		default:
			idx := max(1, modIdx)
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_%03d", idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
		}
	case "restart_mid_session":
		switch step {
		case totalCoord - 1:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_rb_rec_idx_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "search": "H48RestartAnchor001"},
			}}}
		case totalCoord:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_rb_rec_body_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": int64(6), "format": "record", "body_runes": 4096},
			}}}
		default:
			idx := max(1, modIdx)
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_rb_%03d", idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
		}
	default:
		switch step {
		case totalCoord - 1:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_idx_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "search": "H48Anchor001"},
			}}}
		case totalCoord:
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_rec_body_%03d", n), Name: "recall", Args: map[string]any{
				"history": map[string]any{"through_ord": 900, "message_id": synthRecallMsgID, "source_seq": int64(6), "format": "record", "body_runes": 4096},
			}}}
		default:
			idx := max(1, modIdx)
			return []api.ToolCall{{ID: synthHostCallID, WireID: fmt.Sprintf("call_h48_%03d", idx), Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod%03d.go", idx)}}}
		}
	}
}

func pc11ScriptedCoordinatorTurnReqEstTCDelta(workload, windowMode string, step, totalCoord, modIdx int) int {
	calls := pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode, step, totalCoord, modIdx)
	if len(calls) == 0 {
		return 0
	}
	return pc11EstimateRequestToolCallsSliceDelta(calls)
}

// pc11ScriptedCoordinatorTurnBindingBytes computes estimateSingleMessageBytes
// (canonical_window.go:353-369: max(1, len(body)) + len(json.Marshal(ToolCalls)))
// directly from independent scripted fixture bodies and tool calls.
func pc11ScriptedCoordinatorTurnBindingBytes(workload, windowMode string, step, totalCoord, modIdx, readBodyBytes int, occ pc11ScriptedOccurrenceSizes) int {
	if step <= 1 {
		return max(1, occ.firstUserPromptBytes)
	}
	if workload == "restart_mid_session" && step == 151 {
		return max(1, occ.restartCkptBytes) + max(1, occ.restartBoot2PromptBytes)
	}
	calls := pc11ScriptedCoordinatorTurnToolCalls(workload, windowMode, step, totalCoord, modIdx)
	tcBytes := pc11EstimateToolCallsMarshalBytes(calls)
	bodyBytes := readBodyBytes
	if bodyBytes <= 0 {
		switch workload {
		case "worker_fanout":
			switch step {
			case 2:
				bodyBytes = occ.requestToolsTaskBytes
			case 3:
				bodyBytes = occ.fanoutDispatch3Bytes
			case 4:
				bodyBytes = occ.fanoutWaitWakeBytes
			default:
				if occ.fanoutUpdateProgressBytes > 0 {
					bodyBytes = occ.fanoutUpdateProgressBytes
				} else {
					bodyBytes = occ.updateProgressBytes
				}
			}
		case "implementation_long":
			switch step {
			case totalCoord - 3:
				bodyBytes = occ.writeImplBytes
			case totalCoord - 2:
				bodyBytes = occ.updateProgressBytes
			case totalCoord - 1:
				bodyBytes = occ.recallIndexBytes
			case totalCoord:
				bodyBytes = occ.recallRecordBytes
			}
		default:
			switch step {
			case totalCoord - 1:
				bodyBytes = occ.recallIndexBytes
			case totalCoord:
				bodyBytes = occ.recallRecordBytes
			}
		}
	}
	return tcBytes + max(1, bodyBytes)
}

type pc11DeclaredCompactionPolicy struct {
	budgetTriggerPct         int
	targetTokensPct          int
	hardCeilingPct           int
	pruneProtectTailMessages int
	keepRecentMessages       int
	messageSlice             int
	summaryMessageTokens     int
	sessionMinSavingsTokens  int
	minSavingsPct            int
}

// pc11LoadDeclaredCompactionPolicy reads declared compaction bounds directly
// from shipped compaction.yaml without calling production compaction decision
// helpers (architecture.md: independent workload oracle).
func pc11LoadDeclaredCompactionPolicy(cfg ConfigBudgetSnapshot) (pc11DeclaredCompactionPolicy, error) {
	raw, err := config.Read(config.Rel("packs/painted-wolf/platform/host/compaction.yaml"))
	if err != nil {
		return pc11DeclaredCompactionPolicy{}, fmt.Errorf("read compaction.yaml: %w", err)
	}
	var doc struct {
		BudgetTriggerPct         int `yaml:"budget_trigger_pct"`
		TargetTokensPct          int `yaml:"target_tokens_pct"`
		HardCeilingPct           int `yaml:"hard_ceiling_pct"`
		PruneProtectTailMessages int `yaml:"prune_protect_tail_messages"`
		KeepRecentMessages       int `yaml:"keep_recent_messages"`
		MessageSlice             int `yaml:"message_slice"`
		SummaryMessageTokens     int `yaml:"summary_message_tokens"`
		SessionMinSavingsTokens  int `yaml:"session_min_savings_tokens"`
		MinSavingsPct            int `yaml:"min_savings_pct"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return pc11DeclaredCompactionPolicy{}, fmt.Errorf("parse compaction.yaml: %w", err)
	}
	p := pc11DeclaredCompactionPolicy{
		budgetTriggerPct:         doc.BudgetTriggerPct,
		targetTokensPct:          doc.TargetTokensPct,
		hardCeilingPct:           doc.HardCeilingPct,
		pruneProtectTailMessages: doc.PruneProtectTailMessages,
		keepRecentMessages:       doc.KeepRecentMessages,
		messageSlice:             doc.MessageSlice,
		summaryMessageTokens:     doc.SummaryMessageTokens,
		sessionMinSavingsTokens:  doc.SessionMinSavingsTokens,
		minSavingsPct:            doc.MinSavingsPct,
	}
	if cfg.BudgetTriggerPct > 0 {
		p.budgetTriggerPct = cfg.BudgetTriggerPct
	}
	if p.budgetTriggerPct <= 0 {
		p.budgetTriggerPct = 60
	}
	if p.targetTokensPct <= 0 {
		p.targetTokensPct = 35
	}
	if p.hardCeilingPct <= 0 {
		// live_budget.go:161 resets HardCeilingTokens and NormalizeConfig
		// derives it from ModelContextWindow * 85 / 100 (compactor_config.go:278).
		p.hardCeilingPct = 85
	}
	if p.pruneProtectTailMessages <= 0 {
		p.pruneProtectTailMessages = 8
	}
	if p.keepRecentMessages < p.pruneProtectTailMessages {
		p.keepRecentMessages = max(16, p.pruneProtectTailMessages)
	}
	if p.messageSlice <= 0 {
		p.messageSlice = 80
	}
	if p.summaryMessageTokens <= 0 {
		p.summaryMessageTokens = 512
	}
	if p.sessionMinSavingsTokens <= 0 {
		p.sessionMinSavingsTokens = 256
	}
	if p.minSavingsPct < 25 {
		// Estimated token measurements require at least 25% savings
		// (compaction_measure.go:108-110).
		p.minSavingsPct = 25
	}
	return p, nil
}

// pc11DeclaredCompactionTrigger evaluates the declared compaction policy
// independently from fixture inputs (percentage threshold, hard ceiling, and
// row bound). It distinguishes immediate foreground hard-ceiling overflow from
// background compaction scheduling eligibility.
func pc11DeclaredCompactionTrigger(
	budgetEst, effectiveLiveBudget, hardCeiling, curRows, nextRows, maxLiveRows int,
	policy pc11DeclaredCompactionPolicy,
) (foregroundFit, rowTriggered, pctTriggered, backgroundEligible bool) {
	foregroundFit = hardCeiling > 0 && budgetEst > hardCeiling
	rowTriggered = maxLiveRows > 0 && nextRows > maxLiveRows
	pctTriggered = effectiveLiveBudget > 0 && policy.budgetTriggerPct > 0 &&
		budgetEst*100 >= effectiveLiveBudget*policy.budgetTriggerPct
	backgroundEligible = curRows > policy.pruneProtectTailMessages && (rowTriggered || pctTriggered)
	return foregroundFit, rowTriggered, pctTriggered, backgroundEligible
}

type pc11HistTurn struct {
	capTokens         int
	minTokens         int
	providerUsageCap  int // provider-tokenizer wire usage for calibration (independent of billing counter)
	bindingTokens     int // unprojected canonical EstimateMessagesTokens (compaction.go:76)
	bindingBytes      int // canonical_window.go:353-369 estimateSingleMessageBytes (0 falls back to driverTokens()*4)
	fitBindingTokens  int // publisher-projected EstimateMessagesTokens (request_fit.go:103)
	oaiToolExtra      int // OpenAI tool_call JSON framing delta for this turn (0 if no tool calls)
	reqEstTCDelta     int // modelcall.EstimateRequestInput marshaled []api.ToolCall delta (0 if no tool calls)
	startOrd          int // canonical transcript start ordinal (0 for synthetic summary rows)
	modIdx            int // 1-based scripted module file index (0 for non-read turns; differs from readIdx on restart Boot 2)
	readIdx           int // 1-based scripted read/command handle index (0 for non-read turns)
	rows              int
	isSummary         bool
	isProtectedIntent bool
}

func (t pc11HistTurn) driverTokens() int {
	if t.bindingTokens > 0 {
		return t.bindingTokens
	}
	return t.capTokens
}

func (t pc11HistTurn) driverBytes() int {
	if t.bindingBytes > 0 {
		return t.bindingBytes
	}
	return t.driverTokens() * 4
}

func (t pc11HistTurn) fitDriverTokens() int {
	if t.fitBindingTokens > 0 {
		return t.fitBindingTokens
	}
	return t.driverTokens()
}

// pc11VisibleTurns projects canonical transcript turns through the in-memory
// foreground held-fit cutoff (request_fit.go:245 applyFitCut), always retaining
// compaction summaries and protected user-intent rows. When viewCoveredThroughOrd
// > 0, planViewSplice (working_set.go:233-252) caps the view.Messages splice at
// min(viewCoveredThroughOrd, wsStartOrd-1): retained non-summary turns before
// wsStart whose end ordinal <= viewCoveredThroughOrd come from view.Messages
// (projection.go:155-164,293-300: tool rows do not rehydrate ToolFeedback), so
// BOTH request_fit.go:103 and turn_request.go:184 count unprojected driverTokens()
// on the same candidate.Messages / req.Messages; turns at/after wsStart OR
// appended after viewCoveredThroughOrd come from canonical tail and contribute
// publisher-projected fitDriverTokens().
func pc11VisibleTurns(canonical []pc11HistTurn, heldFitStart, wsStart, viewCoveredThroughOrd int) (vis []pc11HistTurn, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra int) {
	if heldFitStart < 0 {
		heldFitStart = 0
	}
	if heldFitStart > len(canonical) {
		heldFitStart = len(canonical)
	}
	vis = make([]pc11HistTurn, 0, len(canonical))
	for i, t := range canonical {
		if i < heldFitStart && !t.isSummary && !t.isProtectedIntent {
			continue
		}
		inSplicedView := viewCoveredThroughOrd > 0 &&
			i < wsStart &&
			!t.isSummary &&
			!t.isProtectedIntent &&
			t.startOrd > 0 &&
			t.startOrd+t.rows-1 <= viewCoveredThroughOrd
		visTurn := t
		if inSplicedView {
			// Preserve the spliced view.Messages cost on the visible copy (without
			// mutating canonical histTurns) so foreground drop loops and request_fit.go:103
			// / turn_request.go:184 use the unprojected spliced estimate.
			visTurn.fitBindingTokens = t.driverTokens()
		}
		vis = append(vis, visTurn)
		visFitDriver += visTurn.fitDriverTokens()
		// model_metadata.go:200 (Registry.RequestBudget) runs transcript.Project(req.Messages)
		// before modelcall.EstimateRequestInput, so raw EstimateRequestInput sees projected
		// tool results even for retained view.Messages turns.
		visProjectedFitDriver += t.fitDriverTokens()
		visCap += t.capTokens
		visMin += t.minTokens
		if t.providerUsageCap > 0 {
			visProviderCap += t.providerUsageCap
		} else {
			visProviderCap += t.capTokens
		}
		visRows += t.rows
		visOAIToolExtra += t.oaiToolExtra
	}
	return vis, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra
}

func pc11AdvanceHeldFitStart(canonical []pc11HistTurn, heldFitStart, droppedCount int) int {
	pos := heldFitStart
	dropped := 0
	for pos < len(canonical) && dropped < droppedCount {
		if !canonical[pos].isSummary && !canonical[pos].isProtectedIntent {
			dropped++
		}
		pos++
	}
	return pos
}

// pc11BackgroundBudgetTokens independently models the declared background
// compaction budget scaling (compaction.go:76, compaction_token_observation.go:43-49)
// using pure fixture integer arithmetic (never calling production ProjectBilled):
//   - Before observation (cold start or immediately after reboot): adds the
//     clamped cold-start reserve min(15000, effectiveLiveBudget*25/100) to
//     history-only canonical workingEst.
//   - After observation: scales workingEst by the floored integer ratio
//     workingEst * prevReportedPrompt / prevTranscriptEst when
//     prevReportedPrompt > prevTranscriptEst (flooring at workingEst otherwise).
//
// Here prevReportedPrompt is the scripted prior call's billed wire input
// (standing + tools + volatile + wire-projected history), while
// prevTranscriptEst is the canonical message estimate excluding tools
// (turn_request.go:184). By contrast, foreground request fit (request_fit.go:101-108)
// adds tools into TranscriptEstimate before scaling and then applies a +10%
// composition-change margin onto the full frame+history input.
func pc11BackgroundBudgetTokens(calibratedActive bool, workingEst, prevReportedPrompt, prevTranscriptEst, effectiveLiveBudget int) int {
	if workingEst < 0 {
		workingEst = 0
	}
	cold := 15000
	if effectiveLiveBudget > 0 {
		if capCold := effectiveLiveBudget * 25 / 100; cold > capCold {
			cold = capCold
		}
	}
	if !calibratedActive || prevReportedPrompt <= 0 || prevTranscriptEst <= 0 {
		return workingEst + cold
	}
	if prevReportedPrompt <= prevTranscriptEst {
		return workingEst
	}
	return int(int64(workingEst) * int64(prevReportedPrompt) / int64(prevTranscriptEst))
}

// pc11MeetsCompactionSavingsFloor checks both the absolute minimum savings
// (session_min_savings_tokens) and the percentage savings floor (>= 25% for
// estimated token counts, matching compaction_measure.go:108-113).
func pc11MeetsCompactionSavingsFloor(droppedNewTokens int, policy pc11DeclaredCompactionPolicy) bool {
	if droppedNewTokens <= policy.summaryMessageTokens {
		return false
	}
	pct := max(policy.minSavingsPct, 25)
	minSavings := max(policy.sessionMinSavingsTokens, (droppedNewTokens*pct+99)/100)
	return droppedNewTokens-policy.summaryMessageTokens >= minSavings
}

// pc11EvaluateBackgroundAdoption distinguishes background scheduling from a
// justified compaction adoption:
//   - Never drops protected/recent rows below max(pruneProtectTailMessages, keepRecentMessages).
//   - Starts with declared message_slice as the initial page limit and requires
//     both absolute and >=25% savings (pc11MeetsCompactionSavingsFloor) even on
//     rowTriggered pages, doubling the page up to min(MaxCompactionRows, initial*4)
//     when the first page fails the usefulness test (matching reduction_page.go).
//   - Hard row recovery (simRows+1 < curRows without meeting token savings) is
//     permitted ONLY after the page has grown to exhaust all eligible rows up to
//     maxPageRows — never bypassing savings checks on the initial page.
func pc11EvaluateBackgroundAdoption(
	histTurns []pc11HistTurn,
	curHistDriver, curRows, targetRoom int,
	rowTriggered bool,
	policy pc11DeclaredCompactionPolicy,
) (dropCount int, adopt bool) {
	return pc11EvaluateBackgroundAdoptionBounded(histTurns, len(histTurns), curHistDriver, curRows, targetRoom, rowTriggered, policy)
}

// pc11AttemptResumeRows matches attempt_ledger.go:17: after a no-reduction
// background compaction attempt, repeat attempts for the same generation/rule
// are suppressed until 32 new canonical rows are appended or a new user intent
// arrives (attempt_control.go:70-94, 129-145).
const pc11AttemptResumeRows = 32

func pc11AttemptAdmitted(suppressedAtOrd, currentOrd int) bool {
	if suppressedAtOrd <= 0 {
		return true
	}
	return currentOrd-suppressedAtOrd >= pc11AttemptResumeRows
}

// pc11CompactionReplacementRows is the canonical row count emitted by
// compactionReplacement (compactor.go:142-175): 1 user checkpoint bridge +
// 1 assistant continuation summary.
const pc11CompactionReplacementRows = 2

// pc11MinimalCompactionReplacementTokens returns the canonical
// EstimateMessagesTokens of compactionReplacement(source, nil, compactionSummary{}, "")
// used by session_reduction.go:34-37 to test whether any reduction is reclaimable
// before rendering a full continuation summary.
func pc11MinimalCompactionReplacementTokens() int {
	const checkpointBridge = "Prior conversation compacted. Continuation context follows."
	return compaction.EstimateMessagesTokens([]compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: checkpointBridge},
		{Role: string(api.MessageRoleAssistant), Content: ""},
	})
}

// pc11EvaluateBackgroundCompactionAttempt models compaction.go:80-90,
// compactor.go:119-122, session_reduction.go:34-37,64-80, and
// attempt_control.go:136-145 in pure canonical units:
//   - maxTokens = cfg.TargetTokens (lowered to workingTokens-1 only under rowPressure).
//   - If canonical workingTokens <= maxTokens, baseline.Compact returns reason="under_target"
//     and attempts.settlePage suppresses repeat attempts for attemptResumeRows (32) rows.
//   - If no eligible unprotected turns exist before wsStart, returns "protected_history"
//     (suppresses retries).
//   - If even the minimal replacement fails usefulCompaction (session_reduction.go:34-37),
//     returns "insufficient_reclaimable_space" (suppresses retries).
//   - Only if the minimal replacement clears usefulCompaction while the full rendered
//     replacement fails usefulReduction (session_reduction.go:64-80) does it return
//     "insufficient_savings" (does NOT suppress retries).
func pc11EvaluateBackgroundCompactionAttempt(
	workingTokens, workingRows, targetTokens int,
	rowTriggered bool,
	histTurns []pc11HistTurn,
	wsStart int,
	policy pc11DeclaredCompactionPolicy,
) (dropCount int, adopt, suppress bool, reason string) {
	maxTokens := targetTokens
	if rowTriggered && workingTokens <= maxTokens {
		maxTokens = max(1, workingTokens-1)
	}
	if workingTokens <= maxTokens {
		return 0, false, true, "under_target"
	}
	hasEligible := false
	for i := 0; i < min(len(histTurns), wsStart); i++ {
		if !histTurns[i].isProtectedIntent {
			hasEligible = true
			break
		}
	}
	if !hasEligible {
		return 0, false, true, "protected_history"
	}
	dropCount, adopt = pc11EvaluateBackgroundAdoptionBounded(histTurns, wsStart, workingTokens, workingRows, maxTokens, rowTriggered, policy)
	if adopt {
		return dropCount, true, false, "adopted"
	}
	minPolicy := policy
	minPolicy.summaryMessageTokens = pc11MinimalCompactionReplacementTokens()
	if _, minUseful := pc11EvaluateBackgroundAdoptionBounded(histTurns, wsStart, workingTokens, workingRows, maxTokens, rowTriggered, minPolicy); !minUseful {
		return 0, false, true, "insufficient_reclaimable_space"
	}
	return 0, false, false, "insufficient_savings"
}

// pc11SettleBackgroundAttempt mirrors attempt_control.go:129-161 (settlePage +
// settleSynthesis):
//   - successful adoption (deterministic or synthesisPublished==true) clears
//     suppression (0);
//   - settlePage no-reduction outcomes (under_target, protected_history,
//     insufficient_reclaimable_space) settle attemptNoReduction immediately;
//   - insufficient_savings hands off to synthesis fallback; if synthesis
//     publishes (synthesisPublished==true) no suppression is recorded, whereas
//     if synthesis also publishes nothing (e.g. host_48cell_matrix_test.go:1018,1352
//     sets UtilityCallsDisabled) settleSynthesis settles attemptNoReduction and
//     suppresses repeat attempts for attemptResumeRows (32) appended rows.
func pc11SettleBackgroundAttempt(coveredThroughOrd int, adopt, suppress bool, attemptReason string, synthesisPublished bool) int {
	if adopt || synthesisPublished {
		return 0
	}
	if suppress || attemptReason == "insufficient_savings" {
		return coveredThroughOrd
	}
	return 0
}

func pc11EvaluateBackgroundAdoptionBounded(
	histTurns []pc11HistTurn,
	eligibleCount, curHistDriver, curRows, targetRoom int,
	rowTriggered bool,
	policy pc11DeclaredCompactionPolicy,
) (dropCount int, adopt bool) {
	minRetainedRows := max(policy.pruneProtectTailMessages, policy.keepRecentMessages)
	initialSlice := policy.messageSlice
	if initialSlice <= 0 {
		initialSlice = 80
	}
	maxPageRows := min(messageview.MaxCompactionRows, initialSlice*4)
	eligibleEnd := min(len(histTurns), max(0, eligibleCount))
	eligibleTurns := histTurns[:eligibleEnd]

	for pageLimit := initialSlice; ; {
		drops, simRows, droppedNewTokens, droppedNewRows, exhausted := pc11SliceBackgroundPage(
			eligibleTurns, curHistDriver, curRows, targetRoom, minRetainedRows, pageLimit, policy.keepRecentMessages,
		)
		if drops == 0 || droppedNewRows == 0 {
			return 0, false
		}
		useful := pc11MeetsCompactionSavingsFloor(droppedNewTokens, policy)
		if useful && (!rowTriggered || simRows+pc11CompactionReplacementRows < curRows) {
			return drops, true
		}
		if exhausted || pageLimit >= maxPageRows {
			// compactSession (session_reduction.go:34-37,64-80) requires usefulCompaction
			// and usefulReduction even on the final exhausted page; there is no
			// row-relief-only bypass for summary adoption.
			return 0, false
		}
		pageLimit = min(maxPageRows, max(pageLimit+1, pageLimit*2))
	}
}

// pc11ActiveWorkingSetAlloc derives the active-turn working-set allocation from
// declared constants (working_set.go:13,15,24-34 and compaction/tokens.go:92-104).
func pc11ActiveWorkingSetAlloc(effectiveLiveBudget, hardCeiling, targetTokens int) (rows, tokens int) {
	const (
		activeTurnWorkingSetRows = 128
		activeTurnRecentTokens   = 16384
		defaultColdStartTokens   = 15000
		coldStartMaxWindowPct    = 25
	)
	coldStart := defaultColdStartTokens
	if effectiveLiveBudget > 0 {
		coldStart = min(coldStart, effectiveLiveBudget*coldStartMaxWindowPct/100)
	}
	tokens = max(activeTurnRecentTokens, targetTokens/2)
	if historyShare := hardCeiling - coldStart; historyShare > 0 {
		tokens = min(tokens, historyShare)
	}
	return activeTurnWorkingSetRows, tokens
}

// pc11AdvanceWorkingSetStart holds the active working-set cutoff while its
// suffix fits within (allocRows, allocTokens) and advances it by lessReserve()
// (stable_cutoff.go:17,39-48) once exceeded.
func pc11AdvanceWorkingSetStart(histTurns []pc11HistTurn, wsStart, allocRows, allocTokens int) int {
	return pc11AdvanceWorkingSetStartWithPending(histTurns, wsStart, 0, 0, 0, allocRows, allocTokens)
}

// pc11AdvanceWorkingSetStartWithPending mirrors working_set.go:24-34,211-216 +
// canonical_window.go:353-369 + stable_cutoff.go:39-48,88-185 on the post-persist
// durable history strictly after the latest protected user-intent row
// (existing histTurns plus the current step's newly persisted rows), gating grid
// snaps on gridWindowCapable (feasible full stride + protected tail),
// forwardGridAnchorEligible (rows/tokens/bytes >= 1/3 of pick), and
// denseGridAnchorEligible (dense canonical ordinals + half reserve headroom in
// rows, tokens, and bytes).
func pc11AdvanceWorkingSetStartWithPending(histTurns []pc11HistTurn, wsStart, pendingRows, pendingTokens, pendingBytes, allocRows, allocTokens int) int {
	if len(histTurns) <= 1 {
		return 0
	}
	// working_set.go:212-216: selectWorkingSetBoundary operates strictly on
	// rows[idx+1:] after the latest protected user-intent row.
	minStart := 1
	for i := len(histTurns) - 1; i >= 0; i-- {
		if histTurns[i].isProtectedIntent {
			minStart = i + 1
			break
		}
	}
	if minStart >= len(histTurns) {
		return len(histTurns)
	}
	wsStart = min(max(wsStart, minStart), len(histTurns)-1)
	allocBytes := min(4<<20, allocTokens*4)
	if pendingBytes <= 0 && pendingTokens > 0 {
		pendingBytes = pendingTokens * 4
	}
	wsRows, wsTokens, wsBytes := pendingRows, pendingTokens, pendingBytes
	for i := wsStart; i < len(histTurns); i++ {
		wsRows += histTurns[i].rows
		wsTokens += histTurns[i].driverTokens()
		wsBytes += histTurns[i].driverBytes()
	}
	if wsRows <= allocRows && wsTokens <= allocTokens && wsBytes <= allocBytes {
		return wsStart
	}
	// Protected latest exchange bound (stable_cutoff.go:90,99): when a separate
	// pending exchange is present (pendingRows > 0), that pending exchange is the
	// protected tail, so every existing histTurns entry may be dropped (floor/pick
	// can advance to len(histTurns), leaving only the pending exchange). Without a
	// separate pending exchange, the last histTurns entry is protected (max index
	// len(histTurns)-1).
	protectedIdx := len(histTurns) - 1
	if pendingRows > 0 {
		protectedIdx = len(histTurns)
	}
	// Floor: earliest suffix fitting within alloc (stable_cutoff.go:58-70).
	floor := wsStart
	floorRows, floorTokens, floorBytes := wsRows, wsTokens, wsBytes
	for floor < protectedIdx && (floorRows > allocRows || floorTokens > allocTokens || floorBytes > allocBytes) {
		floorRows -= histTurns[floor].rows
		floorTokens -= histTurns[floor].driverTokens()
		floorBytes -= histTurns[floor].driverBytes()
		floor++
	}
	// Reserve allocation (stable_cutoff.go:39-48).
	const prefixGridRowStep = 32
	reserveRows := allocRows - min(prefixGridRowStep, allocRows/2)
	tokenReserve := min(max(2048, allocTokens/16), allocTokens/4)
	reserveTokens := allocTokens - tokenReserve
	byteReserve := min(max(8192, allocBytes/16), allocBytes/4)
	reserveBytes := allocBytes - byteReserve

	pick := floor
	pickRows, pickTokens, pickBytes := floorRows, floorTokens, floorBytes
	for pick < protectedIdx && (pickRows > reserveRows || pickTokens > reserveTokens || pickBytes > reserveBytes) {
		pickRows -= histTurns[pick].rows
		pickTokens -= histTurns[pick].driverTokens()
		pickBytes -= histTurns[pick].driverBytes()
		pick++
	}

	// Protected latest exchange rows (pending exchange if present, else last turn).
	protectedRows := pendingRows
	if protectedRows <= 0 {
		protectedRows = histTurns[len(histTurns)-1].rows
	}
	// gridWindowCapable (stable_cutoff.go:117-123): require allocRows > 32 and
	// feasible window from floor >= 32 + protectedRows.
	gridCapable := allocRows > prefixGridRowStep && floorRows >= prefixGridRowStep+protectedRows
	if !gridCapable || pick >= len(histTurns) || histTurns[pick].startOrd <= 0 {
		return pick
	}
	anchorOrd := (histTurns[pick].startOrd + prefixGridRowStep/2) / prefixGridRowStep * prefixGridRowStep
	if floor < len(histTurns) && histTurns[floor].startOrd > 0 && anchorOrd <= histTurns[floor].startOrd {
		anchorOrd = (histTurns[floor].startOrd/prefixGridRowStep + 1) * prefixGridRowStep
	}
	anchor := -1
	for i := floor; i < len(histTurns); i++ {
		if histTurns[i].startOrd >= anchorOrd {
			anchor = i
			break
		}
	}
	if anchor <= floor || anchor >= protectedIdx {
		return pick
	}
	anchorRows, anchorTokens, anchorBytes := pendingRows, pendingTokens, pendingBytes
	for i := anchor; i < len(histTurns); i++ {
		anchorRows += histTurns[i].rows
		anchorTokens += histTurns[i].driverTokens()
		anchorBytes += histTurns[i].driverBytes()
	}
	if anchor >= pick {
		// forwardGridAnchorEligible (stable_cutoff.go:127-136).
		if anchor == pick || (anchorRows*3 >= pickRows && anchorTokens*3 >= pickTokens && anchorBytes*3 >= pickBytes) {
			return anchor
		}
		return pick
	}
	// denseGridAnchorEligible (stable_cutoff.go:144-185): dense canonical
	// ordinals across [floor..end), hard-budget satisfaction, and >= half
	// reserve headroom in every dimension (rows, tokens, bytes).
	dense := true
	prevEnd := 0
	for i := floor; i < len(histTurns); i++ {
		t := histTurns[i]
		if t.isSummary || t.isProtectedIntent || t.startOrd <= 0 {
			continue
		}
		if prevEnd > 0 && t.startOrd != prevEnd+1 {
			dense = false
			break
		}
		prevEnd = t.startOrd + max(1, t.rows) - 1
	}
	if !dense || anchorRows > allocRows || anchorTokens > allocTokens || anchorBytes > allocBytes {
		return pick
	}
	retainsHalfReserve := func(limit, reserveLimit, used int) bool {
		if limit <= 0 || used <= reserveLimit {
			return true
		}
		res := limit - reserveLimit
		return (limit - used) >= (res+1)/2
	}
	if retainsHalfReserve(allocRows, reserveRows, anchorRows) &&
		retainsHalfReserve(allocTokens, reserveTokens, anchorTokens) &&
		retainsHalfReserve(allocBytes, reserveBytes, anchorBytes) {
		return anchor
	}
	return pick
}

// pc11ResolveWorkingSetStartOrd mirrors compaction.go:57-61,322 (loadCompactionPage)
// and projection.go:256-289 + stable_cutoff.go:388-412 (applyViewWithSnapshot's
// holdWorkingSet) on the supplied history slice plus the step's pending rows,
// starting from heldWorkOrd (0 after cutoffViewChanged or cutoffRebuilt).
func pc11ResolveWorkingSetStartOrd(turns []pc11HistTurn, heldWorkOrd, nextOrd, pendingRows, pendingTokens, pendingBytes, allocRows, allocTokens int) int {
	if len(turns) <= 1 {
		return heldWorkOrd
	}
	wsIdx := 1
	if heldWorkOrd > 0 {
		wsIdx = len(turns)
		for i, ct := range turns {
			if !ct.isSummary && !ct.isProtectedIntent && ct.startOrd >= heldWorkOrd {
				wsIdx = i
				break
			}
		}
	}
	nextWs := pc11AdvanceWorkingSetStartWithPending(turns, wsIdx, pendingRows, pendingTokens, pendingBytes, allocRows, allocTokens)
	if nextWs < len(turns) {
		return turns[nextWs].startOrd
	}
	return nextOrd
}

// pc11MapWorkingSetIndex maps a canonical working-set start ordinal onto the
// current compacted histTurns slice (skipping synthetic summary and protected
// user-intent rows).
func pc11MapWorkingSetIndex(histTurns []pc11HistTurn, wsStartOrd int) int {
	if wsStartOrd <= 0 {
		return min(1, len(histTurns))
	}
	for i, ht := range histTurns {
		if !ht.isSummary && !ht.isProtectedIntent && ht.startOrd >= wsStartOrd {
			return i
		}
	}
	return len(histTurns)
}

// pc11NoteFitWorkingSetOrd mirrors stable_cutoff.go:416-438 (noteFit): when a
// foreground fit drops turns up to heldFitStart, st.work advances to st.fit if
// tighter so subsequent background compaction can summarize what the fit omitted.
func pc11NoteFitWorkingSetOrd(histTurns []pc11HistTurn, heldFitStart, heldWorkOrd int) int {
	for i := max(0, heldFitStart); i < len(histTurns); i++ {
		if !histTurns[i].isSummary && !histTurns[i].isProtectedIntent && histTurns[i].startOrd > 0 {
			if histTurns[i].startOrd > heldWorkOrd {
				return histTurns[i].startOrd
			}
			break
		}
	}
	return heldWorkOrd
}

// pc11ForegroundFitTrigger evaluates the declared foreground request fit gate
// (request_fit.go:107,137-142,212-217):
//   - inputLimit = max(hardCeiling, frameInput + hardCeiling/4)
//   - ceiling = min(inputLimit, physicalResidual)
//   - calibrated = rawInput + ceil(rawInput/10) only when in-memory provider
//     token calibration is active (compaction_token_observation.go:21): false on
//     Boot 1 step 1 and on Boot 2 step 151 after restart.
//   - With MaxTokens <= 0, request_fit.go:139-142 retains history by shrinking
//     output whenever calibrated <= ceiling, even if rawInput > hardCeiling; a
//     history rewrite is authorized ONLY when calibrated > ceiling.
func pc11ForegroundFitTrigger(
	calibratedActive bool,
	frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual int,
) (triggered bool, targetRoom int) {
	trig, fgBudget, fgReserve := pc11ForegroundFitTriggerCalibrated(
		calibratedActive, frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual,
		0, 0, 0,
	)
	if !trig {
		return false, 0
	}
	return true, max(0, fgBudget-fgReserve)
}

// pc11ForegroundFitTriggerCalibrated evaluates request_fit.go:101-108,131-162
// with independent fixture integer calibration (adding tools into TranscriptEstimate
// before scaling, then applying the +10% composition-change margin). Returns
// (triggered, fgBudget, fgReserve) where fgBudget is the pre-append history
// capacity before subtracting fgReserve.
func pc11ForegroundFitTriggerCalibrated(
	calibratedActive bool,
	frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual int,
	prevReportedPrompt, prevTranscriptEst, toolsTokens int,
) (triggered bool, fgBudget, fgReserve int) {
	return pc11ForegroundFitTriggerCalibratedWithWindow(
		calibratedActive, frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual,
		0, 0, 0, prevReportedPrompt, prevTranscriptEst, toolsTokens, 0, 0, 0,
	)
}

// pc11EstimateRequestToolCallsSliceDelta computes the exact modelcall.EstimateRequestInput
// (request_budget.go:44-60) tool-call JSON overhead over compaction.EstimateMessagesTokens
// (compaction/tokens.go:148-160) for a scripted tool-call slice.
func pc11EstimateRequestToolCallsSliceDelta(calls []api.ToolCall) int {
	rawTC, err := json.Marshal(calls)
	if err != nil {
		return 0
	}
	compEst := 0
	for _, tc := range calls {
		compEst += tokenest.EstimateDefault(tc.Name)
		if len(tc.Args) > 0 {
			if rawArgs, mErr := json.Marshal(tc.Args); mErr == nil {
				compEst += tokenest.EstimateDefault(string(rawArgs))
			}
		}
	}
	return max(0, tokenest.EstimateDefault(string(rawTC))-compEst)
}

// pc11EstimateToolCallsMarshalBytes returns the exact len(json.Marshal(calls))
// byte count that estimateSingleMessageBytes (canonical_window.go:353-369)
// charges for an assistant tool-call message.
func pc11EstimateToolCallsMarshalBytes(calls []api.ToolCall) int {
	if len(calls) == 0 {
		return 0
	}
	rawTC, err := json.Marshal(calls)
	if err != nil {
		return 1
	}
	return max(1, len(rawTC))
}

// pc11ForegroundFitTriggerCalibratedWithWindow models request_fit.go:95-108,123-162
// and model_metadata.go:200 including:
//   - Registry.RequestBudget calling transcript.Project(req.Messages) before
//     modelcall.EstimateRequestInput (estRawHistDelta adjusts estInputRaw to
//     projected tool results while observed*1.1 uses unprojected curHistDriver),
//   - modelcall.EstimateRequestInput (request_budget.go:44-60) per-message +16
//     and marshaled ToolCalls overhead (budget.Input = max(estInputRaw, observed*1.1)),
//   - MaxTokens <= 0 output-reserve shrinkage (lines 143-147:
//     reserve = max(128, min(reserve, (window - headroom - frameBudgetInput)/4))).
func pc11ForegroundFitTriggerCalibratedWithWindow(
	calibratedActive bool,
	frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual int,
	physicalWindow, headroom, outputReserve int,
	prevReportedPrompt, prevTranscriptEst, toolsTokens int,
	frameEstOverhead, histEstOverhead, estRawHistDelta int,
) (triggered bool, fgBudget, fgReserve int) {
	scale := func(x int) int {
		if !calibratedActive || prevReportedPrompt <= 0 || prevTranscriptEst <= 0 {
			return x
		}
		denom := prevTranscriptEst + toolsTokens
		if denom <= 0 || prevReportedPrompt <= denom {
			return x
		}
		return int(int64(x) * int64(prevReportedPrompt) / int64(denom))
	}
	estFrameRaw := frameInput + max(0, frameEstOverhead)
	frameBudgetInput := estFrameRaw
	if calibratedActive {
		// request_fit.go:101-108,133,137: max(EstimateRequestInput(frame), observed*1.1).
		sFrame := scale(frameInput)
		frameBudgetInput = max(estFrameRaw, sFrame+(sFrame+9)/10)
	}
	inputLimit := hardCeiling
	if hardCeiling > 0 {
		inputLimit = max(hardCeiling, frameBudgetInput+hardCeiling/4)
	}
	ceiling := inputLimit
	if physicalWindow > 0 {
		reserve := max(128, min(4096, physicalWindow/8))
		if outputReserve > 0 {
			reserve = min(reserve, outputReserve)
		}
		if availAfterFrame := physicalWindow - headroom - frameBudgetInput; availAfterFrame > 128 {
			reserve = max(128, min(reserve, availAfterFrame/4))
		}
		effectiveResidual := max(0, physicalWindow-headroom-reserve)
		if ceiling <= 0 || effectiveResidual < ceiling {
			ceiling = effectiveResidual
		}
	} else if physicalResidual > 0 && (ceiling <= 0 || physicalResidual < ceiling) {
		ceiling = physicalResidual
	}
	rawInput := frameInput + curHistDriver + stepNewCap
	estInputRaw := rawInput + estRawHistDelta + max(0, frameEstOverhead) + max(0, histEstOverhead)
	calibrated := estInputRaw
	if calibratedActive {
		sRaw := scale(rawInput)
		calibrated = max(estInputRaw, sRaw+(sRaw+9)/10)
	}
	if ceiling > 0 && calibrated > ceiling {
		// request_fit.go:162: capacity = max(1, (ceiling - frameBudget) * fullHistory / max(1, budgetInput - frameBudget)).
		fullHistory := curHistDriver + stepNewCap
		var capacity int
		if calibrated > frameBudgetInput && fullHistory > 0 {
			capacity = max(1, (ceiling-frameBudgetInput)*fullHistory/max(1, calibrated-frameBudgetInput))
		} else {
			effectiveCeiling := ceiling
			if calibratedActive {
				effectiveCeiling = ceiling * 10 / 11
			}
			capacity = max(0, effectiveCeiling-frameInput)
		}
		histReserve := min(max(2048, capacity/16), capacity/4)
		// Subtract stepNewCap so callers dropping from pre-append curHistDriver
		// leave room for stepNewCap within capacity.
		return true, max(0, capacity-stepNewCap), histReserve
	}
	return false, 0, 0
}

// pc11SliceBackgroundPage selects up to pageLimit rows of eligible unprotected
// turns, skipping any isProtectedIntent turn (matching session_reduction.go:22-23,
// where removedCompactionMessages excludes ContextPinned rows while keeping them
// in retained so subsequent unprotected exchanges remain reducible).
func pc11SliceBackgroundPage(
	histTurns []pc11HistTurn,
	curHistDriver, curRows, targetRoom, minRetainedRows, pageLimit, keepRecent int,
) (drops, simRows, droppedNewTokens, droppedNewRows int, exhausted bool) {
	simHist := curHistDriver
	simRows = curRows
	slicedRows := 0
	for i := 0; i < len(histTurns); i++ {
		d := histTurns[i]
		if d.isProtectedIntent {
			// Skip protected user-intent row so it stays in retained without stalling
			// compaction of subsequent unprotected exchanges.
			continue
		}
		if simRows-d.rows < minRetainedRows {
			return drops, simRows, droppedNewTokens, droppedNewRows, true
		}
		if slicedRows >= pageLimit {
			return drops, simRows, droppedNewTokens, droppedNewRows, false
		}
		overTokens := simHist > targetRoom
		overRows := simRows > keepRecent
		if !overTokens && !overRows {
			return drops, simRows, droppedNewTokens, droppedNewRows, true
		}
		simHist -= d.driverTokens()
		simRows -= d.rows
		slicedRows += d.rows
		if !d.isSummary {
			droppedNewTokens += d.driverTokens()
			droppedNewRows += d.rows
		}
		drops++
	}
	return drops, simRows, droppedNewTokens, droppedNewRows, true
}

// pc11DropForegroundFitTurns drops oldest non-protected turns while over
// fgTargetRoom or targetRows, preserving every isProtectedIntent turn, summary
// head, and the latest trailing unprotected exchange.
func pc11DropForegroundFitTurns(
	histTurns []pc11HistTurn,
	curHistDriver, curHistCap, curHistMin, curRows, fgTargetRoom, targetRows, minTailRows int,
) (kept []pc11HistTurn, newDriver, newCap, newMin, newRows, droppedCount int) {
	return pc11DropForegroundFitTurnsWithReserve(
		histTurns, curHistDriver, curHistCap, curHistMin, curRows, fgTargetRoom, 0, targetRows, minTailRows,
	)
}

// pc11DropForegroundFitTurnsWithReserve models DeterministicFitWithReserve
// (deterministic_fit.go:9,137-220):
//   - Distinguishes minimum drop (newDriver <= fgBudget) from reserve target
//     (newDriver <= max(0, fgBudget - fgReserve)).
//   - With positive canonical startOrd on body turns, aligns the drop to the
//     nearest absolute ordinal multiple of fitDropBlockMessages (32) strictly
//     past minimum, falling back to target when reserve > 0 and the anchor falls
//     short (deterministic_fit.go:140-158,211-218).
//   - Without positive ordinals, rounds upward by relative row position.
//   - Never drops past blockCap (minTailRows body floor), protected intent,
//     summary head, or the last trailing unprotected exchange.
func pc11DropForegroundFitTurnsWithReserve(
	histTurns []pc11HistTurn,
	curHistDriver, curHistCap, curHistMin, curRows, fgBudget, fgReserve, targetRows, minTailRows int,
) (kept []pc11HistTurn, newDriver, newCap, newMin, newRows, droppedCount int) {
	const fitDropBlockMessages = 32
	// Collect droppable body turn indices (excluding summary head and protected intent).
	droppable := make([]int, 0, len(histTurns))
	bodyRows := 0
	for i, turn := range histTurns {
		if !turn.isProtectedIntent && !turn.isSummary {
			droppable = append(droppable, i)
			bodyRows += turn.rows
		}
	}
	if len(droppable) <= 1 {
		return append([]pc11HistTurn(nil), histTurns...), curHistDriver, curHistCap, curHistMin, curRows, 0
	}
	// Preserve the last trailing unprotected exchange.
	maxDropIdx := len(droppable) - 1
	// Compute minimum drop (to satisfy fgBudget and targetRows) and reserve target.
	simDriver := curHistDriver
	simRows := curRows
	minimum := 0
	for minimum < maxDropIdx {
		t := histTurns[droppable[minimum]]
		overTokens := simDriver > fgBudget
		overRows := simRows > targetRows && simRows-t.rows >= minTailRows
		if !overTokens && !overRows {
			break
		}
		simDriver -= t.fitDriverTokens()
		simRows -= t.rows
		minimum++
	}
	if minimum == 0 {
		return append([]pc11HistTurn(nil), histTurns...), curHistDriver, curHistCap, curHistMin, curRows, 0
	}
	target := minimum
	if fgReserve > 0 {
		reserveBudget := max(0, fgBudget-fgReserve)
		for target < maxDropIdx && simDriver > reserveBudget {
			t := histTurns[droppable[target]]
			simDriver -= t.fitDriverTokens()
			simRows -= t.rows
			target++
		}
	}
	// Compute blockCap (largest drop leaving at least minTailRows body rows).
	blockCap := 0
	remBodyRows := bodyRows
	for blockCap < maxDropIdx {
		r := histTurns[droppable[blockCap]].rows
		if remBodyRows-r < minTailRows {
			break
		}
		remBodyRows -= r
		blockCap++
	}
	chosen := target
	if target < blockCap {
		var blocked int
		targetTurn := histTurns[droppable[target]]
		if targetTurn.startOrd > 0 {
			// Nearest absolute ordinal multiple of 32 strictly past minimum
			// (deterministic_fit.go:144-157).
			anchor := ((targetTurn.startOrd + fitDropBlockMessages/2) / fitDropBlockMessages) * fitDropBlockMessages
			for {
				at := maxDropIdx
				for j := 0; j < maxDropIdx; j++ {
					if ord := histTurns[droppable[j]].startOrd; ord >= anchor && ord > 0 {
						at = j
						break
					}
				}
				if at > minimum || at == maxDropIdx {
					blocked = at
					break
				}
				anchor += fitDropBlockMessages
			}
		} else {
			// Fallback without ordinals: round dropped rows upward to 32-row boundary.
			droppedRows := 0
			for j := 0; j < target; j++ {
				droppedRows += histTurns[droppable[j]].rows
			}
			wantRows := ((droppedRows + fitDropBlockMessages - 1) / fitDropBlockMessages) * fitDropBlockMessages
			blocked = target
			accRows := droppedRows
			for blocked < maxDropIdx && accRows+histTurns[droppable[blocked]].rows <= wantRows {
				accRows += histTurns[droppable[blocked]].rows
				blocked++
			}
		}
		if fgReserve > 0 && blocked < target {
			chosen = target
		} else if blocked > blockCap {
			chosen = blockCap
		} else {
			chosen = max(minimum, blocked)
		}
	}
	// Apply the chosen drop count across droppable indices.
	dropSet := make(map[int]bool, chosen)
	newDriver, newCap, newMin, newRows = curHistDriver, curHistCap, curHistMin, curRows
	for j := 0; j < chosen; j++ {
		idx := droppable[j]
		dropSet[idx] = true
		t := histTurns[idx]
		newDriver -= t.fitDriverTokens()
		newCap -= t.capTokens
		newMin -= t.minTokens
		newRows -= t.rows
	}
	kept = make([]pc11HistTurn, 0, len(histTurns)-chosen)
	for i, turn := range histTurns {
		if !dropSet[i] {
			kept = append(kept, turn)
		}
	}
	return kept, newDriver, newCap, newMin, newRows, chosen
}

// pc11ForegroundFitWithOmissionRefit runs the request_fit.go:457-514 fixed-point
// refit loop: after dropping turns for fgBudget/fgReserve, it recomputes the
// resulting disjoint omission notices and refits if their cost grew, converging
// cleanly without reintroducing already-covered leading ordinals.
func pc11ForegroundFitWithOmissionRefit(
	canonical []pc11HistTurn,
	heldFitStart, leadingChromeRows int,
	visTurns []pc11HistTurn,
	visFitDriver, visCap, visMin, visRows int,
	fgBudget, fgReserve, trimNoticeTokens, priorOmissionBindTok, priorOmissionWireTok, targetRows, minTailRows int,
	counter promptcachesim.UnitCounter,
) (kept []pc11HistTurn, newDriver, newCap, newMin, newRows, droppedCount, nextHeld, omBindTok, omWireTok int, err error) {
	curOmBind := priorOmissionBindTok
	kept, newDriver, newCap, newMin, newRows = visTurns, visFitDriver, visCap, visMin, visRows
	nextHeld = heldFitStart
	for pass := 0; pass < 4; pass++ {
		// DeterministicFitWithReserve (deterministic_fit.go:30) always deducts
		// contextTrimNotice() when over budget in addition to pinned omission
		// notice references in head (request_fit.go:491-507).
		passBudget := max(0, fgBudget-trimNoticeTokens-curOmBind)
		var dCount int
		k, d, c, m, r, dCount := pc11DropForegroundFitTurnsWithReserve(
			visTurns, visFitDriver, visCap, visMin, visRows, passBudget, fgReserve, targetRows, minTailRows,
		)
		if dCount == 0 {
			return visTurns, visFitDriver, visCap, visMin, visRows, 0, heldFitStart, priorOmissionBindTok, priorOmissionWireTok, nil
		}
		candHeld := pc11AdvanceHeldFitStart(canonical, heldFitStart, dCount)
		intervals := pc11DisjointOmissionIntervals(leadingChromeRows, canonical, candHeld)
		nextOmBind, nextOmWire, omErr := pc11MeasureOmissionNotices(intervals, counter)
		if omErr != nil {
			return nil, 0, 0, 0, 0, 0, 0, 0, 0, omErr
		}
		kept, newDriver, newCap, newMin, newRows, droppedCount, nextHeld, omBindTok, omWireTok = k, d, c, m, r, dCount, candHeld, nextOmBind, nextOmWire
		if nextOmBind == curOmBind {
			break
		}
		curOmBind = nextOmBind
	}
	return kept, newDriver, newCap, newMin, newRows, droppedCount, nextHeld, omBindTok, omWireTok, nil
}

// pc11ScriptedStepInputRows returns the number of canonical transcript rows
// arriving at the input boundary of coordinator call `step` (verified against
// canonical transcript storage rather than provider message envelopes):
//   - Call 1 receives only the opening user prompt (1 row).
//   - On worker_fanout call 3, call 2's parallel 3-task dispatch yields 1
//     canonical assistant message + 3 distinct tool-result rows (4 rows).
//   - Every other call receives 2 rows: either (assistant tool_use + tool
//     result) from the prior call, or on restart_mid_session call 151, (call
//     150's checkpoint assistant reply + Boot 2's new user prompt).
func pc11ScriptedStepInputRows(workload string, step int) int {
	if step == 1 {
		return 1
	}
	if workload == "worker_fanout" {
		switch step {
		case 3:
			return 4
		case 4:
			return 6 // wait call + wait result + 3 worker summaries + [host:loop-wake]
		}
	}
	return 2
}

// buildPC11ScriptedWorkloadPlanFromManifest derives a 100% candidate-independent
// scripted workload plan strictly from shipped repo/fixture sources, YAML
// configs, AllowanceManifest, window spec, and producer script definitions.
// It NEVER inspects candidate captures or measured candidate lengths.
func buildPC11ScriptedWorkloadPlanFromManifest(
	workload string,
	winSpec host48WindowSpec,
	routeKind, modelID string,
	cfg ConfigBudgetSnapshot,
	manifest AllowanceManifest,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
) (pc11ScriptedWorkloadPlan, error) {
	wSpec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		return pc11ScriptedWorkloadPlan{}, fmt.Errorf("unsupported workload %q", workload)
	}
	coordAllow, ok := findProducerAllowance(manifest.SendInventory, modelcall.ProducerCoordinator)
	if !ok {
		return pc11ScriptedWorkloadPlan{}, fmt.Errorf("manifest %s/%s missing coordinator allowance", workload, winSpec.ID)
	}

	compPolicy, err := pc11LoadDeclaredCompactionPolicy(cfg)
	if err != nil {
		return pc11ScriptedWorkloadPlan{}, err
	}
	physicalResidual := max(0, manifest.Window.PhysicalWindowTokens-manifest.Window.ExpectedOutputReserve-manifest.Window.ExpectedHeadroom)
	// Keep the two distinct limits explicit:
	//   - maxForeground: allowance_manifest.go static foreground capacity cap (maxIn).
	//   - configuredHardCeiling: live_budget.go:161 + NormalizeConfig 85% ceiling
	//     (cfg.HardCeilingTokens used by request_fit.go:119, compaction.go:63,
	//     and working_set.go:24-34 before output-reserve shrinkage).
	maxForeground := coordAllow.MaxInputTokensPerSend
	configuredHardCeiling := manifest.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
	framingAllowance := max(64, coordAllow.FramingAllowanceTokens)
	hardCeiling := configuredHardCeiling
	// Row-count compaction bound from canonicalTailBounds (canonical_window.go:21):
	// min(MaxCompactionRows, max(UncompactedLimit, ModelContextWindow/512)), where
	// ApplyLiveBudget sets ModelContextWindow to EffectiveLiveBudgetTokens (compaction.yaml:5).
	maxLiveRows := min(messageview.MaxCompactionRows, max(history.UncompactedLimit, manifest.Window.EffectiveLiveBudgetTokens/512))
	targetTokens := manifest.Window.EffectiveLiveBudgetTokens * compPolicy.targetTokensPct / 100
	wsAllocRows, wsAllocTokens := pc11ActiveWorkingSetAlloc(manifest.Window.EffectiveLiveBudgetTokens, hardCeiling, targetTokens)

	src, err := measurePC11ExecutableScriptedSources(workload, winSpec.ID, routeKind, cfg, profile, counter)
	if err != nil {
		return pc11ScriptedWorkloadPlan{}, err
	}
	// Resolve the fixture provider usage counter (host_48cell_matrix_test.go:828)
	// independently of the caller's billing counter so reported-usage calibration
	// matches the loopback provider on both routes AND cannot shift when simulator
	// billing units change.
	providerCounter := pc11ProviderUsageCounter()
	providerSrc := src
	if providerCounter.Identity != counter.Identity {
		providerSrc, err = measurePC11ExecutableScriptedSources(workload, winSpec.ID, routeKind, cfg, profile, providerCounter)
		if err != nil {
			return pc11ScriptedWorkloadPlan{}, err
		}
	}

	rootGuidanceCap := min(manifest.Script.RootGuidanceBytes/4, cfg.AgentsMDInjectMaxBytes/4)
	coordStandingCap := min(coordAllow.InstructionAllowanceTokens+rootGuidanceCap, maxForeground)
	workerStandingCap := min(cfg.WorkerPersonaLimitBytes/4+cfg.WorkerToolsLimitBytes/4, maxForeground)
	coordStandingMin := min(src.coordStandingMin, coordStandingCap)
	workerStandingMin := min(src.workerStandingMin, workerStandingCap)
	coordStandingDriver := min(src.coordStandingDriver, maxForeground)
	titleCap := min(1024, physicalResidual)

	inputs := PC11ReferenceDerivationInputs{
		Workload:                     workload,
		WindowMode:                   winSpec.ID,
		Route:                        routeKind,
		Model:                        modelID,
		TariffName:                   sched.Name,
		PhysicalWindowTokens:         manifest.Window.PhysicalWindowTokens,
		EffectiveLiveBudgetTokens:    manifest.Window.EffectiveLiveBudgetTokens,
		MaxForegroundInputTokens:     maxForeground,
		PhysicalResidualTokens:       physicalResidual,
		FramingAllowanceTokens:       framingAllowance,
		ScriptedStandingTokens:       coordStandingDriver,
		ScriptedStandingDriverTokens: coordStandingDriver,
		ScriptedVolatileTailTokens:   src.volatileTailBase + src.turnStatePending,
		MaxLiveHistoryRows:           maxLiveRows,
		MinEligiblePrefixTokens:      profile.Bounds.MinEligible,
		ExpectedCoordCalls:           wSpec.coordCalls,
		ExpectedWorkerCalls:          wSpec.workerCalls,
		ExpectedMinUtilityCalls:      wSpec.minUtilityCalls,
	}

	steps := make([]pc11ScriptedStepSpec, 0, wSpec.coordCalls+wSpec.workerCalls+wSpec.minUtilityCalls)
	steps = append(steps, pc11ScriptedStepSpec{
		producer:               modelcall.ProducerSessionTitle,
		occurrenceIndex:        1,
		streamKey:              "session_title|1",
		framingAllowanceTokens: titleCap,
		stepGap:                2 * time.Second,
	})

	var histTurns []pc11HistTurn
	curHistDriver := 0
	curHistCap := 0
	curHistMin := 0
	curRows := 0
	// SeedProgress on implementation_long (host_48cell_matrix_test.go:1075, harness.go:305-311)
	// persists 2 canonical transcript-chrome rows before the opening user prompt (ord 3):
	//   - ord 1: MessageKindWorkflowBoundary (event="started", Visibility: internal) via
	//     EnsureSessionWorkflow (workflow/ambient.go:34-68) -> admission.go:262 -> StartBoundaryMessages.
	//   - ord 2: MessageKindProgressUpdate (initial=true, Visibility: transcript) via
	//     update_progress -> progress/sql_transition.go:46,88 -> progress/transcript.go:5-26.
	// readBoundedSuffix (compaction.go:167, canonical_window.go:181) counts both rows toward
	// bounds.maxRows before FilterPromptHistory (message_transcript.go:260) removes them.
	workflowBoundaryChromeRows := 0
	if workload == "implementation_long" {
		workflowBoundaryChromeRows = 2
	}
	wsStart := 0
	heldWorkOrd := 0 // cutoffTracker.heldWorkingSet (stable_cutoff.go:271-272,286)
	wsStartOrd := 0
	cutCount := 0
	firstCutStep := 0
	var cutSteps []PC11AuthorizedCutStep
	// Instruction pin budget matching promptassembly.MarkContextPins (compaction.go:63,
	// assembly.go:87-117): all user instruction messages fitting within this budget
	// stay ContextPinned across turns (including both Boot 1 opener and Boot 2 prompt).
	instructionPinBudget := min(8192, max(256, hardCeiling/5))
	trimNoticeTokens := tokenest.EstimateDefault(guidance.ContextTrimNotice)
	heldFitStart := 0
	attemptSuppressedOrd := 0
	viewCoveredThroughOrd := 0
	nextOrd := 1 + workflowBoundaryChromeRows
	var priorContinuation *messageview.Continuation
	prevReportedPrompt := 0
	prevTranscriptEst := 0

	for step := 1; step <= wSpec.coordCalls; step++ {
		stepNewCap, stepNewMin := pc11ScriptedCoordinatorTurnTokens(workload, step, wSpec.coordCalls, src.occ)
		stepNewProviderCap := stepNewCap
		if providerCounter.Identity != counter.Identity {
			stepNewProviderCap, _ = pc11ScriptedCoordinatorTurnTokens(workload, step, wSpec.coordCalls, providerSrc.occ)
		}
		stepNewBinding := pc11ScriptedCoordinatorTurnBindingTokens(workload, step, wSpec.coordCalls, src.hostEstOcc)
		stepNewFitBinding := pc11ScriptedCoordinatorTurnFitBindingTokens(workload, step, wSpec.coordCalls, src.hostEstOcc)
		stepModIdx := 0
		stepReadIdx := 0
		stepReadBodyBytes := 0
		if callID, relPath, modIdx, readIdx, isRead := pc11ScriptedModReadParams(workload, step, wSpec.coordCalls); isRead {
			rMin, rCap, rBind, rFitBind, rBodyBytes, rErr := pc11MeasureModReadStep(
				workload, winSpec.ID, callID, relPath, modIdx, readIdx, cfg.ChunkTokenThreshold, counter,
			)
			if rErr != nil {
				return pc11ScriptedWorkloadPlan{}, rErr
			}
			stepNewMin, stepNewCap, stepNewBinding, stepNewFitBinding, stepReadBodyBytes = rMin, rCap, rBind, rFitBind, rBodyBytes
			stepNewProviderCap = rCap
			if providerCounter.Identity != counter.Identity {
				_, pCap, _, _, _, pErr := pc11MeasureModReadStep(
					workload, winSpec.ID, callID, relPath, modIdx, readIdx, cfg.ChunkTokenThreshold, providerCounter,
				)
				if pErr != nil {
					return pc11ScriptedWorkloadPlan{}, pErr
				}
				stepNewProviderCap = pCap
			}
			stepModIdx = modIdx
			stepReadIdx = readIdx
		}
		stepRows := pc11ScriptedStepInputRows(workload, step)
		stepBindingBytes := pc11ScriptedCoordinatorTurnBindingBytes(workload, winSpec.ID, step, wSpec.coordCalls, stepModIdx, stepReadBodyBytes, src.occ)
		if workload == "restart_mid_session" && step == 151 {
			// Boot 2 starts a new human submission, closing Boot 1's active working set
			// and resetting in-memory cutoffTracker and calibration state.
			remainingPin := instructionPinBudget - src.occ.restartBoot2PromptTok
			for i := len(histTurns) - 1; i >= 0; i-- {
				if !histTurns[i].isProtectedIntent {
					continue
				}
				if histTurns[i].driverTokens() <= remainingPin {
					remainingPin -= histTurns[i].driverTokens()
				} else {
					histTurns[i].isProtectedIntent = false
				}
			}
			wsStart = len(histTurns)
			heldWorkOrd = 0
			wsStartOrd = 0
			heldFitStart = 0
			attemptSuppressedOrd = 0
			prevReportedPrompt = 0
			prevTranscriptEst = 0
		} else if len(histTurns) > 1 {
			// compaction.go:57-61,322 (loadCompactionPage): BG_PAGE seeds originals
			// from current view.Messages up to effective coverage plus newer rows
			// (histTurns), reading cutoffTracker.heldWorkingSet without mutating st.work.
			wsStartOrd = pc11ResolveWorkingSetStartOrd(histTurns, heldWorkOrd, nextOrd, stepRows, stepNewBinding, stepBindingBytes, wsAllocRows, wsAllocTokens)
			wsStart = pc11MapWorkingSetIndex(histTurns, wsStartOrd)
		}
		stepStandingMin := coordStandingMin
		stepTurnState, fitStepTurnState, provStepTurnState := pc11StepTurnStateTokens(workload, step, wSpec.coordCalls, src, providerSrc)
		stepVolatile := src.volatileTailBase + stepTurnState
		fitStepVolatile := src.fitVolatileTailBase + fitStepTurnState
		providerStandingDriver := min(providerSrc.coordStandingDriver, maxForeground)
		providerStepVolatile := providerSrc.volatileTailBase + provStepTurnState
		if workload == "worker_fanout" {
			switch step {
			case 2:
				stepVolatile = src.volatileTailFanoutP2 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP2 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase2Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP2 + provStepTurnState
			case 3:
				stepStandingMin = min(src.fanoutPhase3Min, coordStandingCap)
				stepVolatile = src.volatileTailWorkers + stepTurnState
				fitStepVolatile = src.fitVolatileTailWorkers + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase3Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailWorkers + provStepTurnState
			case 4:
				// coordinator-flow.yaml:40-44: once the 3 workers deliver results with
				// manifest_bound_surface absent, host policy routes step 4 to
				// implement_overlay_promote (26 floor tools).
				stepStandingMin = min(src.fanoutPhase4Min, coordStandingCap)
				stepVolatile = src.volatileTailFanoutP4 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP4 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase4Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP4 + provStepTurnState
			case 5:
				// coordinator-flow.yaml:89-93 + batch_facts.go:13-18: after step 4's
				// update_progress(p1=done, acknowledge_results=[...]), BatchReadyForSynthesis
				// becomes true and host policy requires transitioning to implement_synthesis
				// (which omits `task`, so turn_orientation.go:80-88 omits spawnInjectTok).
				stepStandingMin = min(src.fanoutPhase5Min, coordStandingCap)
				stepVolatile = src.volatileTailFanoutP5 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP5 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase5Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP5 + provStepTurnState
			default:
			}
		}

		// Each worker_fanout coordinator step transitions surface/tools by host policy:
		// step 2: request_tools("task") adds task to implement_investigate;
		// step 3: workers_in_flight > 0 -> implement_park (coordinator-flow.yaml:80);
		// step 4: workers_delivered > 0 -> implement_overlay_promote (coordinator-flow.yaml:40-44);
		// step 5: BatchReadyForSynthesis -> implement_synthesis (coordinator-flow.yaml:89-93).
		authorizedStanding := workload == "worker_fanout" && (step == 2 || step == 3 || step == 4 || step == 5)
		// Foreground fit measures projection.frame (standing prompt + pre-history
		// AGENTS.md + volatile tail + modelcall/request_budget.go:61-65 fit tool estimate)
		// using host tokenest.EstimateDefault (strictly independent of billing counter)
		// on BOTH routes (request_fit.go:131-133).
		fitFrameInput := min(src.fitStandingPromptOnly+src.fitPreHistoryAgentsMD+src.coordFitToolsOnly, maxForeground) + fitStepVolatile
		if workload == "worker_fanout" {
			switch step {
			case 2:
				fitFrameInput = min(src.fitFanoutPhase2Driver, maxForeground) + fitStepVolatile
			case 3:
				fitFrameInput = min(src.fitFanoutPhase3Driver, maxForeground) + fitStepVolatile
			case 4:
				fitFrameInput = min(src.fitFanoutPhase4Driver, maxForeground) + fitStepVolatile
			case 5:
				fitFrameInput = min(src.fitFanoutPhase5Driver, maxForeground) + fitStepVolatile
			default:
			}
		}
		calibratedActive := step > 1 && !(workload == "restart_mid_session" && step == 151)
		// Host per-call chronology (verified against projection.go + compaction.go +
		// stream.go:424): after call step-1 finishes, OBSERVE_TOKENS(step-1) records
		// (prevReportedPrompt, prevTranscriptEst), tool execution persists call step-1's
		// rows (stepNewBinding, stepRows), and Schedule -> BG_PAGE evaluates durable
		// SQLite history (workingTokens = curHistDriver + stepNewBinding,
		// workingRows = curRows + stepRows) using call step-1's calibration, publishing
		// any new CompactionView before FIT_REQ(step).
		workingTokens := curHistDriver + stepNewBinding
		workingRows := curRows + stepRows
		coveredThroughOrd := nextOrd + stepRows - 1
		budgetEst := pc11BackgroundBudgetTokens(calibratedActive, workingTokens, prevReportedPrompt, prevTranscriptEst, manifest.Window.EffectiveLiveBudgetTokens)
		_, rowTriggered, _, backgroundEligible := pc11DeclaredCompactionTrigger(
			budgetEst, manifest.Window.EffectiveLiveBudgetTokens, hardCeiling,
			workingRows+workflowBoundaryChromeRows, workingRows+workflowBoundaryChromeRows, maxLiveRows, compPolicy,
		)
		if step == 1 {
			backgroundEligible = false
		}
		authorizedCut := false
		retCap := 0
		retMin := 0
		restartCutoffReset := workload == "restart_mid_session" && step == 151 && cutCount > 0
		if backgroundEligible && pc11AttemptAdmitted(attemptSuppressedOrd, coveredThroughOrd) {
			// Preview the first eligible slice of unprotected turns to render the real
			// 2-row compaction replacement (checkpoint bridge + RenderContinuation).
			estSlice := make([]pc11HistTurn, 0, min(len(histTurns), compPolicy.messageSlice/2))
			for i := 0; i < min(len(histTurns), wsStart) && len(estSlice) < max(1, compPolicy.messageSlice/2); i++ {
				if !histTurns[i].isProtectedIntent {
					estSlice = append(estSlice, histTurns[i])
				}
			}
			_, repBindTok, _, _, repErr := pc11RenderScriptedCompactionReplacement(
				manifest.Window.EffectiveLiveBudgetTokens, priorContinuation, estSlice, counter,
			)
			if repErr != nil {
				return pc11ScriptedWorkloadPlan{}, repErr
			}
			evalPolicy := compPolicy
			evalPolicy.summaryMessageTokens = repBindTok
			// Pure canonical compaction.go:80-90 + compactor.go:119-122 + attempt_control.go:136-145:
			// checks under_target (workingTokens <= maxTokens) before selecting a replacement,
			// never deducting simulator wire stepNewCap or standing framing.
			dropCount, adopt, suppress, attemptReason := pc11EvaluateBackgroundCompactionAttempt(
				workingTokens, workingRows, targetTokens, rowTriggered, histTurns, wsStart, evalPolicy,
			)
			if adopt {
				attemptSuppressedOrd = pc11SettleBackgroundAttempt(coveredThroughOrd, true, suppress, attemptReason, false)
				droppedTurns := make([]pc11HistTurn, 0, dropCount)
				updated := make([]pc11HistTurn, 0, len(histTurns)-dropCount+1)
				droppedSoFar := 0
				droppedRows := 0
				for _, turn := range histTurns {
					if !turn.isProtectedIntent && droppedSoFar < dropCount {
						droppedTurns = append(droppedTurns, turn)
						curHistDriver -= turn.driverTokens()
						curHistCap -= turn.capTokens
						curHistMin -= turn.minTokens
						curRows -= turn.rows
						droppedRows += turn.rows
						droppedSoFar++
						continue
					}
					updated = append(updated, turn)
				}
				var nextCont *messageview.Continuation
				var repFitBindTok, repWireTok int
				nextCont, repBindTok, repFitBindTok, repWireTok, repErr = pc11RenderScriptedCompactionReplacement(
					manifest.Window.EffectiveLiveBudgetTokens, priorContinuation, droppedTurns, counter,
				)
				if repErr != nil {
					return pc11ScriptedWorkloadPlan{}, repErr
				}
				repProviderWireTok := repWireTok
				if providerCounter.Identity != counter.Identity {
					_, _, _, repProviderWireTok, repErr = pc11RenderScriptedCompactionReplacement(
						manifest.Window.EffectiveLiveBudgetTokens, priorContinuation, droppedTurns, providerCounter,
					)
					if repErr != nil {
						return pc11ScriptedWorkloadPlan{}, repErr
					}
				}
				priorContinuation = nextCont
				authorizedCut = true
				cutCount++
				if firstCutStep == 0 {
					firstCutStep = step
				}
				// Place the 2-row compaction replacement ahead of page.retained
				// (session_reduction.go:22-23,63). Keep canonical binding,
				// publisher-projected fit binding, and simulator wire tokens distinct.
				summaryTurn := pc11HistTurn{
					capTokens:        repWireTok,
					minTokens:        0,
					providerUsageCap: repProviderWireTok,
					bindingTokens:    repBindTok,
					fitBindingTokens: repFitBindTok,
					rows:             pc11CompactionReplacementRows,
					isSummary:        true,
				}
				prePublishHist := histTurns
				histTurns = append([]pc11HistTurn{summaryTurn}, updated...)
				// CompactionView covers through coveredThroughOrd post-FilterPromptHistory,
				// so initial workflow boundary chrome rows are never reloaded again, and
				// the new view generation invalidates any prior in-memory heldFit cutoff
				// and retires prior foreground omission notices.
				workflowBoundaryChromeRows = 0
				heldFitStart = 0
				viewCoveredThroughOrd = coveredThroughOrd
				// projection.go:256-289 (applyViewWithSnapshot) + stable_cutoff.go:271-283:
				// APPLY_VIEW calls holdWorkingSet on the supplied pre-view history
				// (prePublishHist), hitting cutoffViewChanged (clearing st.work to 0) and
				// computing + persisting the updated st.work in the same update, then
				// splicing with planViewSplice.
				if len(prePublishHist) > 1 {
					wsStartOrd = pc11ResolveWorkingSetStartOrd(prePublishHist, 0, nextOrd, stepRows, stepNewBinding, stepBindingBytes, wsAllocRows, wsAllocTokens)
					heldWorkOrd = wsStartOrd
				} else {
					heldWorkOrd = 0
				}
				wsStart = pc11MapWorkingSetIndex(histTurns, wsStartOrd)
				curHistDriver += repBindTok
				curHistCap += repWireTok
				curRows += pc11CompactionReplacementRows
				triggerName := "background_pct"
				if rowTriggered {
					triggerName = "background_rows"
				}
				cutSteps = append(cutSteps, PC11AuthorizedCutStep{
					CoordOccurrence: step,
					PhysicalStep:    step + 1,
					Trigger:         triggerName,
					DroppedRows:     droppedRows,
					ReplacementRows: pc11CompactionReplacementRows,
					RetainedRows:    curRows,
				})
			} else if nextSup := pc11SettleBackgroundAttempt(coveredThroughOrd, false, suppress, attemptReason, false); nextSup > 0 {
				// host_48cell_matrix_test.go:1018,1352 wires UtilityCallsDisabled,
				// so synthesis fallback publishes nothing (synthesisPublished=false)
				// and settleSynthesis records attemptNoReduction.
				attemptSuppressedOrd = nextSup
			}
		}
		if restartCutoffReset && !authorizedCut {
			// Documented restart-after-compaction cutoff rebuild (stable_cutoff.go:255):
			// losing in-memory cutoffTracker state after Boot 1 compaction costs one
			// explained reset when Boot 2 cold-start BG_PAGE did not already publish;
			// uncompacted sessions (cutCount == 0) stay warm (I8).
			authorizedCut = true
			cutCount++
			cutSteps = append(cutSteps, PC11AuthorizedCutStep{
				CoordOccurrence: step,
				PhysicalStep:    step + 1,
				Trigger:         "cutoff_rebuilt",
				RetainedRows:    curRows,
			})
		}
		if !authorizedCut && len(histTurns) > 1 && wsStartOrd > heldWorkOrd {
			// projection.go:289 + stable_cutoff.go:407-409: APPLY_VIEW's
			// holdWorkingSet persists st.work when start > st.work.ord on the same
			// view generation.
			heldWorkOrd = wsStartOrd
		}
		// Foreground request fit operates on the visible held-fit slice of canonical
		// history plus any active disjoint omission notices (request_fit.go:153-162,
		// 245,338-341,457-514), advancing heldFitStart without mutating durable histTurns.
		visTurns, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra := pc11VisibleTurns(histTurns, heldFitStart, wsStart, viewCoveredThroughOrd)
		omissionIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
		omissionBindTok, omissionWireTok, omErr := pc11MeasureOmissionNotices(omissionIntervals, counter)
		if omErr != nil {
			return pc11ScriptedWorkloadPlan{}, omErr
		}
		// Compute exact modelcall.EstimateRequestInput (request_budget.go:44-60)
		// per-message (+16) and marshaled ToolCalls overhead over
		// compaction.EstimateMessagesTokens so request_fit.go:107
		// (max(EstimateRequestInput, observed*1.1)) fires identically on both routes.
		frameMsgCount := 3 // standingPrompt + toolProcedures + coordBoard
		if src.fitPreHistoryAgentsMD > 0 {
			frameMsgCount += 2 // agentsMDIndex + preHistoryAgentsMD
		}
		if workload == "implementation_long" || workload == "worker_fanout" {
			frameMsgCount++ // activeWorkflow
		}
		if fitStepTurnState > 0 {
			frameMsgCount++ // turnState
		}
		if workload == "worker_fanout" && step >= 2 {
			frameMsgCount++ // implementSpawn
		}
		// Each frame message has ToolCalls==nil -> json.Marshal(nil)=="null" (+1 token).
		frameEstOverhead := frameMsgCount * 17
		stepOAIToolExtra := pc11ScriptedCoordinatorTurnOAIToolExtra(workload, step, wSpec.coordCalls, src.occ)
		stepReqEstTCDelta := pc11ScriptedCoordinatorTurnReqEstTCDelta(workload, winSpec.ID, step, wSpec.coordCalls, stepModIdx)
		visMsgCount := visRows + len(omissionIntervals) + stepRows
		visToolCallMsgs := 0
		visReqEstTCDelta := 0
		for _, vt := range visTurns {
			if vt.reqEstTCDelta > 0 {
				visToolCallMsgs++
				visReqEstTCDelta += vt.reqEstTCDelta
			}
		}
		if stepReqEstTCDelta > 0 {
			visToolCallMsgs++
			visReqEstTCDelta += stepReqEstTCDelta
		}
		histEstOverhead := visMsgCount*16 + (visMsgCount - visToolCallMsgs) + visReqEstTCDelta
		fgFit, fgBudget, fgReserve := pc11ForegroundFitTriggerCalibratedWithWindow(
			calibratedActive, fitFrameInput, visFitDriver+omissionBindTok, stepNewFitBinding, hardCeiling, physicalResidual,
			manifest.Window.PhysicalWindowTokens, manifest.Window.ExpectedHeadroom, manifest.Window.ExpectedOutputReserve,
			prevReportedPrompt, prevTranscriptEst, src.coordFitToolsOnly,
			frameEstOverhead, histEstOverhead, visProjectedFitDriver-visFitDriver,
		)
		if fgFit {
			targetRows := maxLiveRows - stepRows
			beforeRows := visRows
			var droppedCount, nextHeld int
			var fitErr error
			// DeterministicFitWithReserve (deterministic_fit.go:35-38) runs after
			// the current step's incoming exchange (stepRows) is already appended
			// to projection.history, so those stepRows occupy part of the
			// keepRecentMessages (16) recent-tail floor. Because visTurns here is
			// pre-append, reserve keepRecentMessages - stepRows prior body rows so
			// total retained body rows (prior + stepRows) equals keepRecentMessages.
			preAppendMinTailRows := max(0, compPolicy.keepRecentMessages-stepRows)
			visTurns, _, visCap, visMin, visRows, droppedCount, nextHeld, omissionBindTok, omissionWireTok, fitErr = pc11ForegroundFitWithOmissionRefit(
				histTurns, heldFitStart, workflowBoundaryChromeRows,
				visTurns, visFitDriver, visCap, visMin, visRows,
				fgBudget, fgReserve, trimNoticeTokens, omissionBindTok, omissionWireTok, targetRows, preAppendMinTailRows,
				counter,
			)
			if fitErr != nil {
				return pc11ScriptedWorkloadPlan{}, fitErr
			}
			// Require actual drop progress (never dropping protected intent or summary head).
			if droppedCount > 0 {
				heldFitStart = nextHeld
				// noteFit (stable_cutoff.go:434-436): the active working-set cutoff
				// follows a tighter foreground fit so background compaction can
				// summarize exchanges already omitted by the fit.
				heldWorkOrd = pc11NoteFitWorkingSetOrd(histTurns, heldFitStart, heldWorkOrd)
				if heldWorkOrd > wsStartOrd {
					wsStartOrd = heldWorkOrd
				}
				if heldFitStart > wsStart {
					wsStart = heldFitStart
				}
				visProviderCap = 0
				visOAIToolExtra = 0
				for _, vt := range visTurns {
					if vt.providerUsageCap > 0 {
						visProviderCap += vt.providerUsageCap
					} else {
						visProviderCap += vt.capTokens
					}
					visOAIToolExtra += vt.oaiToolExtra
				}
				// Recompute visFitDriver against updated heldFitStart/wsStart so
				// request_fit.go:103 and turn_request.go:184 share one transcript estimate.
				_, visFitDriver, _, _, _, _, _, _ = pc11VisibleTurns(histTurns, heldFitStart, wsStart, viewCoveredThroughOrd)
				if !authorizedCut {
					authorizedCut = true
					cutCount++
					if firstCutStep == 0 {
						firstCutStep = step
					}
					cutSteps = append(cutSteps, PC11AuthorizedCutStep{
						CoordOccurrence: step,
						PhysicalStep:    step + 1,
						Trigger:         "foreground_fit",
						DroppedRows:     beforeRows - visRows,
						RetainedRows:    visRows,
					})
				} else if len(cutSteps) > 0 {
					// Preserve both causes in diagnostics while charging one physical cut.
					cutSteps[len(cutSteps)-1].Trigger += "+foreground_fit"
					cutSteps[len(cutSteps)-1].RetainedRows = visRows
				}
			}
		}
		expectedLeadingNotice := ""
		if authorizedCut {
			retCap = visCap + omissionWireTok
			if routeKind == "automatic_prefix" {
				// Account for OpenAI tool_call JSON framing once on retained
				// turns after a cut (wire_openai.go:183-190).
				retCap += visOAIToolExtra
				// When foreground fit omits leading pre-opener chrome rows [1..chrome]
				// on automatic_prefix, omission_notice.go:252 inserts a role="system"
				// coverage notice right after AGENTS.md; carry its exact host-rendered
				// text so extractPC11TierHits isolates ONLY that exact block from
				// standing (leaving wireStandingEnd untouched for history coverage).
				postIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
				if workflowBoundaryChromeRows > 0 && len(postIntervals) > 0 &&
					postIntervals[0][0] == 1 && postIntervals[0][1] == int64(workflowBoundaryChromeRows) {
					nText, nErr := pc11RenderOmissionNotice(1, int64(workflowBoundaryChromeRows))
					if nErr != nil {
						return pc11ScriptedWorkloadPlan{}, nErr
					}
					expectedLeadingNotice = nText
				}
			}
			retMin = visMin
		}
		// Accrue ONLY actual scripted history turns & rows (never volatile tail or framing overhead).
		// On restart_mid_session step 151, store Boot 1's checkpoint assistant reply (unprotected,
		// 1 row, 0 tool calls) separately from Boot 2's new human user prompt (isProtectedIntent=true, 1 row).
		if workload == "restart_mid_session" && step == 151 {
			ckptCap := src.occ.restartCkptTok
			boot2Cap := src.occ.restartBoot2PromptTok
			ckptProv := providerSrc.occ.restartCkptTok
			boot2Prov := providerSrc.occ.restartBoot2PromptTok
			ckptBind := src.hostEstOcc.restartCkptTok
			boot2Bind := src.hostEstOcc.restartBoot2PromptTok
			ckptTurn := pc11HistTurn{capTokens: ckptCap, minTokens: ckptCap, providerUsageCap: ckptProv, bindingTokens: ckptBind, bindingBytes: max(1, src.occ.restartCkptBytes), fitBindingTokens: ckptBind, oaiToolExtra: 0, startOrd: nextOrd, rows: 1, isProtectedIntent: false}
			boot2Turn := pc11HistTurn{capTokens: boot2Cap, minTokens: boot2Cap, providerUsageCap: boot2Prov, bindingTokens: boot2Bind, bindingBytes: max(1, src.occ.restartBoot2PromptBytes), fitBindingTokens: boot2Bind, oaiToolExtra: 0, startOrd: nextOrd + 1, rows: 1, isProtectedIntent: true}
			histTurns = append(histTurns, ckptTurn, boot2Turn)
		} else {
			newTurn := pc11HistTurn{
				capTokens:         stepNewCap,
				minTokens:         stepNewMin,
				providerUsageCap:  stepNewProviderCap,
				bindingTokens:     stepNewBinding,
				bindingBytes:      stepBindingBytes,
				fitBindingTokens:  stepNewFitBinding,
				oaiToolExtra:      stepOAIToolExtra,
				reqEstTCDelta:     stepReqEstTCDelta,
				startOrd:          nextOrd,
				modIdx:            stepModIdx,
				readIdx:           stepReadIdx,
				rows:              stepRows,
				isProtectedIntent: step == 1,
			}
			histTurns = append(histTurns, newTurn)
		}
		nextOrd += stepRows
		curHistDriver += stepNewBinding
		curHistCap += stepNewCap
		curHistMin += stepNewMin
		curRows += stepRows
		// Update in-memory token calibration from the actually sent (visible) request
		// for the next call (turn_request.go:184, stream.go:424):
		//   - prevTranscriptEst: host tokenest.EstimateDefault excluding req.Tools.
		//   - prevReportedPrompt: provider-tokenizer billed input (independent of billing counter).
		oaiToolExtra := 0
		if routeKind == "automatic_prefix" {
			oaiToolExtra = visOAIToolExtra + stepOAIToolExtra + providerSrc.openaiToolsWrapperDelta
		}
		providerOmissionWireTok := omissionWireTok
		if providerCounter.Identity != counter.Identity {
			postOmIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
			_, providerOmissionWireTok, omErr = pc11MeasureOmissionNotices(postOmIntervals, providerCounter)
			if omErr != nil {
				return pc11ScriptedWorkloadPlan{}, omErr
			}
		}
		prevTranscriptEst = src.fitStandingPromptOnly + src.fitPreHistoryAgentsMD + fitStepVolatile + visFitDriver + omissionBindTok + stepNewFitBinding
		prevReportedPrompt = providerStandingDriver + providerStepVolatile + visProviderCap + providerOmissionWireTok + stepNewProviderCap + oaiToolExtra

		stepNewCapBilled := stepNewCap
		if routeKind == "automatic_prefix" {
			stepNewCapBilled += stepOAIToolExtra
		}
		steps = append(steps, pc11ScriptedStepSpec{
			producer:                      modelcall.ProducerCoordinator,
			occurrenceIndex:               step,
			streamKey:                     "coordinator",
			checkpoint:                    pc11CheckpointLabel(workload, string(modelcall.ProducerCoordinator), step, 0),
			standingWriteCapTokens:        coordStandingCap,
			minStableStandingTokens:       stepStandingMin,
			newHistoryCapTokens:           stepNewCapBilled,
			newHistoryBindingTokens:       stepNewBinding,
			newHistoryFitBindingTokens:    stepNewFitBinding,
			minStableHistoryPerTurn:       stepNewMin,
			volatileTailTokens:            stepVolatile,
			framingAllowanceTokens:        framingAllowance,
			authorizedStandingTransition:  authorizedStanding,
			authorizedCut:                 authorizedCut,
			retainedCapAfterCut:           retCap,
			retainedMinAfterCut:           retMin,
			expectedLeadingOmissionNotice: expectedLeadingNotice,
			stepGap:                       2 * time.Second,
		})
	}

	if wSpec.workerCalls > 0 {
		workerStep := 0
		for wOrd := 1; wOrd <= 3; wOrd++ {
			for turn := 1; turn <= 2; turn++ {
				workerStep++
				wTok := src.occ.workerPromptTurn
				if turn == 2 {
					wTok = src.occ.workerReadTurn
				}
				steps = append(steps, pc11ScriptedStepSpec{
					producer:                modelcall.ProducerWorker,
					occurrenceIndex:         turn,
					workerOrdinal:           wOrd,
					streamKey:               fmt.Sprintf("worker:%d", wOrd),
					checkpoint:              pc11CheckpointLabel(workload, string(modelcall.ProducerWorker), wSpec.coordCalls, workerStep),
					standingWriteCapTokens:  workerStandingCap,
					minStableStandingTokens: workerStandingMin,
					newHistoryCapTokens:     wTok,
					minStableHistoryPerTurn: wTok,
					volatileTailTokens:      src.workerVolatileTail,
					framingAllowanceTokens:  192,
					stepGap:                 2 * time.Second,
				})
			}
		}
	}

	return pc11ScriptedWorkloadPlan{
		inputs:                 inputs,
		authorizedCutCount:     cutCount,
		firstAuthorizedCutStep: firstCutStep,
		authorizedCutSteps:     cutSteps,
		steps:                  steps,
	}, nil
}

type pc11AlignedStep struct {
	planStep  pc11ScriptedStepSpec
	logicalID string
	route     string
	model     string
	stepIndex int
}

// alignPC11PlanToCapturedExchanges maps each independent plan step to its
// corresponding captured exchange by (producer, occurrence_index[, workerOrdinal])
// WITHOUT allowing captured wire contents to alter any plan token count, cut,
// standing transition, or ceiling.
func alignPC11PlanToCapturedExchanges(
	plan pc11ScriptedWorkloadPlan,
	exchanges []PairedCapturedExchange,
	defaultModel string,
) []pc11AlignedStep {
	type planKey struct {
		producer modelcall.SessionProducerKind
		worker   int
		occ      int
	}
	byKey := make(map[planKey]pc11ScriptedStepSpec, len(plan.steps))
	for _, s := range plan.steps {
		byKey[planKey{producer: s.producer, worker: s.workerOrdinal, occ: s.occurrenceIndex}] = s
	}

	used := make(map[planKey]bool, len(plan.steps))
	aligned := make([]pc11AlignedStep, 0, len(plan.steps))
	coordOcc := 0
	utilityOcc := 0
	workerSessOrd := make(map[string]int)
	workerTurnOcc := make(map[int]int)

	for i, ex := range exchanges {
		stepNum := i + 1
		prod := modelcall.SessionProducerKind(ex.Producer)
		var k planKey
		switch prod {
		case modelcall.ProducerCoordinator:
			coordOcc++
			k = planKey{producer: prod, occ: coordOcc}
		case modelcall.ProducerWorker:
			ord, ok := workerSessOrd[ex.SessionID]
			if !ok {
				ord = len(workerSessOrd) + 1
				workerSessOrd[ex.SessionID] = ord
			}
			workerTurnOcc[ord]++
			k = planKey{producer: prod, worker: ord, occ: workerTurnOcc[ord]}
		default:
			utilityOcc++
			k = planKey{producer: modelcall.ProducerSessionTitle, occ: utilityOcc}
		}
		ps, ok := byKey[k]
		if !ok || used[k] {
			continue
		}
		used[k] = true
		model := strings.TrimSpace(ex.Model)
		if model == "" {
			model = defaultModel
		}
		aligned = append(aligned, pc11AlignedStep{
			planStep:  ps,
			logicalID: ex.LogicalID,
			route:     ex.Route,
			model:     model,
			stepIndex: stepNum,
		})
	}

	nextStep := len(exchanges)
	for _, s := range plan.steps {
		k := planKey{producer: s.producer, worker: s.workerOrdinal, occ: s.occurrenceIndex}
		if used[k] {
			continue
		}
		nextStep++
		aligned = append(aligned, pc11AlignedStep{
			planStep:  s,
			logicalID: fmt.Sprintf("expected-%s-%d-%d", s.producer, s.workerOrdinal, s.occurrenceIndex),
			route:     plan.inputs.Route,
			model:     defaultModel,
			stepIndex: nextStep,
		})
	}
	return aligned
}

// buildPC11ReferenceStepsFromPlan simulates independent scripted publication,
// residency, and TTL expiry strictly from the aligned plan steps without
// reading ANY candidate wire body or observed prefix length.
func buildPC11ReferenceStepsFromPlan(
	plan pc11ScriptedWorkloadPlan,
	aligned []pc11AlignedStep,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
) ([]WorkloadStepSpec, map[string]pc11ReferenceTierBounds) {
	standingTTL := time.Duration(profile.Policy.Lifetime.Standing)
	historyTTL := time.Duration(profile.Policy.Lifetime.History)
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix && profile.Residency != nil {
		standingTTL = profile.Residency.ColdAfter
		historyTTL = profile.Residency.ColdAfter
	}
	minEligible := profile.Bounds.MinEligible
	blockSize := 0
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix && profile.Residency != nil {
		blockSize = profile.Residency.BlockSizeTokens
	}

	streams := make(map[string]*pc11StreamResidency)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	refSteps := make([]WorkloadStepSpec, 0, len(aligned))
	tierBoundsByLID := make(map[string]pc11ReferenceTierBounds, len(aligned))

	for i, item := range aligned {
		s := item.planStep
		if i > 0 {
			gap := s.stepGap
			if gap <= 0 {
				gap = 2 * time.Second
			}
			now = now.Add(gap)
		}

		st := streams[s.streamKey]
		if st == nil {
			st = &pc11StreamResidency{}
			streams[s.streamKey] = st
		}

		standingResident := !s.authorizedStandingTransition &&
			st.standingResident &&
			(st.standingExpiresAt.IsZero() || now.Before(st.standingExpiresAt))
		historyResident := standingResident && st.historyMinTokens > 0 && !s.authorizedCut &&
			(st.historyExpiresAt.IsZero() || now.Before(st.historyExpiresAt))

		eligibleStandingMin := 0
		eligibleStandingCap := 0
		eligibleHistoryMin := 0
		eligibleHistoryCap := 0
		var requiredTiers []string
		if standingResident && st.standingMinTokens >= minEligible {
			eligibleStandingMin = st.standingMinTokens
			eligibleStandingCap = st.standingCapTokens
			requiredTiers = append(requiredTiers, "standing")
		}
		if historyResident && eligibleStandingMin+st.historyMinTokens >= minEligible {
			eligibleHistoryMin = st.historyMinTokens
			eligibleHistoryCap = st.historyCapTokens
			if profile.Lookup != promptcachesim.LookupAutomaticPrefix ||
				pc11AutomaticHistoryGuaranteesBlockCrossing(eligibleStandingMin, st.historyMinTokens, minEligible, blockSize) {
				requiredTiers = append(requiredTiers, "history")
			}
		}

		authorizedWriteCap := s.newHistoryCapTokens
		nextHistCap := eligibleHistoryCap + s.newHistoryCapTokens
		nextHistMin := eligibleHistoryMin + s.minStableHistoryPerTurn
		if s.authorizedStandingTransition {
			authorizedWriteCap = st.historyCapTokens + s.newHistoryCapTokens
			nextHistCap = authorizedWriteCap
			nextHistMin = st.historyMinTokens + s.minStableHistoryPerTurn
		} else if s.authorizedCut {
			authorizedWriteCap = s.retainedCapAfterCut + s.newHistoryCapTokens
			nextHistCap = authorizedWriteCap
			nextHistMin = s.retainedMinAfterCut + s.minStableHistoryPerTurn
		} else if !historyResident && st.historyCapTokens > 0 {
			authorizedWriteCap = st.historyCapTokens + s.newHistoryCapTokens
			nextHistCap = authorizedWriteCap
			nextHistMin = st.historyMinTokens + s.minStableHistoryPerTurn
		}

		usableInput := plan.inputs.PhysicalResidualTokens
		if s.producer == modelcall.ProducerCoordinator || s.producer == modelcall.ProducerWorker {
			usableInput = plan.inputs.MaxForegroundInputTokens
		}

		spec := WorkloadStepSpec{
			LogicalID:                             item.logicalID,
			AttemptIndex:                          1,
			StepIndex:                             item.stepIndex,
			Checkpoint:                            s.checkpoint,
			ProducerKind:                          s.producer,
			Route:                                 item.route,
			Model:                                 item.model,
			IsColdBoundary:                        !standingResident,
			PriceSchedule:                         sched,
			EligibleStandingDemand:                eligibleStandingMin,
			EligibleHistoryDemand:                 eligibleHistoryMin,
			RequiredTierHits:                      requiredTiers,
			SessionUsableInput:                    usableInput,
			ProviderUsableInputAfterOutputReserve: usableInput,
		}

		populatePC11ReferenceStepBins(
			&spec, profile, s, standingResident,
			eligibleStandingCap, eligibleHistoryCap,
			eligibleStandingMin, eligibleHistoryMin,
			authorizedWriteCap, nextHistCap,
			minEligible, blockSize, standingTTL, historyTTL,
		)

		if s.minStableStandingTokens >= minEligible && s.standingWriteCapTokens > 0 {
			st.standingResident = true
			st.standingCapTokens = s.standingWriteCapTokens
			st.standingMinTokens = s.minStableStandingTokens
			if standingTTL > 0 {
				st.standingExpiresAt = now.Add(standingTTL)
			}
		}
		if nextHistMin > 0 && s.standingWriteCapTokens+nextHistCap >= minEligible {
			st.historyCapTokens = nextHistCap
			st.historyMinTokens = nextHistMin
			if historyTTL > 0 {
				st.historyExpiresAt = now.Add(historyTTL)
			}
		}

		refSteps = append(refSteps, spec)
		tierBoundsByLID[item.logicalID] = pc11ReferenceTierBounds{
			streamKey:                     s.streamKey,
			authorizedStandingTransition:  s.authorizedStandingTransition,
			minStandingNeed:               eligibleStandingMin,
			minHistoryNeed:                eligibleHistoryMin,
			expectedLeadingOmissionNotice: s.expectedLeadingOmissionNotice,
		}
	}

	return refSteps, tierBoundsByLID
}

func populatePC11ReferenceStepBins(
	spec *WorkloadStepSpec,
	profile promptcachesim.ResolvedProfile,
	s pc11ScriptedStepSpec,
	standingResident bool,
	eligibleStandingCap, eligibleHistoryCap int,
	eligibleStandingMin, eligibleHistoryMin int,
	authorizedWriteCap, nextHistCap int,
	minEligible, blockSize int,
	standingTTL, historyTTL time.Duration,
) {
	tailTotal := s.volatileTailTokens + s.framingAllowanceTokens
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix {
		refReadCap := pc11AlignAutomaticRead(eligibleStandingCap+eligibleHistoryCap, minEligible, blockSize)
		minReadFloor := pc11AlignAutomaticRead(eligibleStandingMin+eligibleHistoryMin, minEligible, blockSize)
		refTotal := s.standingWriteCapTokens + nextHistCap + tailTotal
		refUncached := max(0, refTotal-refReadCap)
		spec.ReferenceBins = promptcachesim.BillingBins{
			TotalInput: refTotal,
			Read:       refReadCap,
			Uncached:   refUncached,
		}
		spec.MaxUncachedTokens = refUncached
		spec.MinReadFloor = minReadFloor
		spec.EligibleNewContentUnits = 0
		return
	}

	refWriteByTTL := make(map[time.Duration]int)
	maxWriteByTTL := make(map[time.Duration]int)
	refReadCap := eligibleStandingCap + eligibleHistoryCap
	minReadFloor := eligibleStandingMin + eligibleHistoryMin
	refUncached := tailTotal

	if !standingResident && s.standingWriteCapTokens > 0 {
		if s.standingWriteCapTokens >= minEligible {
			refWriteByTTL[standingTTL] = s.standingWriteCapTokens
			maxWriteByTTL[standingTTL] = s.standingWriteCapTokens
		} else {
			refUncached += s.standingWriteCapTokens
		}
	}
	if authorizedWriteCap > 0 {
		if s.standingWriteCapTokens+nextHistCap >= minEligible {
			refWriteByTTL[historyTTL] += authorizedWriteCap
			maxWriteByTTL[historyTTL] += authorizedWriteCap
		} else {
			refUncached += authorizedWriteCap
		}
	}

	refTotal := refReadCap + refUncached
	for _, n := range refWriteByTTL {
		refTotal += n
	}
	spec.ReferenceBins = promptcachesim.BillingBins{
		TotalInput: refTotal,
		Read:       refReadCap,
		WriteByTTL: refWriteByTTL,
		Uncached:   refUncached,
	}
	spec.MaxUncachedTokens = refUncached
	spec.MaxWriteByTTL = maxWriteByTTL
	spec.MinReadFloor = minReadFloor
	if standingResident {
		spec.EligibleNewContentUnits = authorizedWriteCap
	}
}

// validatePC11WorkloadOrdering enforces causal producer ordering for
// worker_fanout:
//   - coord 2 dispatch occurs strictly before every worker exchange,
//   - coord 3 parks on wait(all_workers_idle) before coord 4 wakes,
//   - every worker exchange completes strictly before coord 4 (legitimate wake),
//   - exactly 3 distinct worker sessions each complete 2 strictly ordered turns,
//   - 5 coordinator, 6 worker, and >=1 utility exchanges are present.
func validatePC11WorkloadOrdering(workload string, exchanges []PairedCapturedExchange) []PC11ReferenceCeilingViolation {
	if workload != "worker_fanout" {
		return nil
	}
	var coordCount, coord2Step, coord3Step, coord4Step, workerCount, utilityCount int
	workerTurnsBySess := make(map[string][]int)
	for i, ex := range exchanges {
		step := i + 1
		switch ex.Producer {
		case string(modelcall.ProducerCoordinator):
			coordCount++
			switch coordCount {
			case 2:
				coord2Step = step
			case 3:
				coord3Step = step
			case 4:
				coord4Step = step
			}
		case string(modelcall.ProducerWorker):
			workerCount++
			workerTurnsBySess[strings.TrimSpace(ex.SessionID)] = append(workerTurnsBySess[strings.TrimSpace(ex.SessionID)], step)
		default:
			utilityCount++
		}
	}

	var out []PC11ReferenceCeilingViolation
	if coordCount != 5 || workerCount != 6 || utilityCount < 1 {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex: 0, Invariant: "I18", Metric: "producer_ordering",
			Observed:     fmt.Sprintf("coord=%d worker=%d utility=%d", coordCount, workerCount, utilityCount),
			Allowed:      "coord=5 worker=6 utility>=1",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires 5 coordinator, 6 worker, and >=1 utility exchanges",
		})
	}
	if coord3Step == 0 || coord4Step == 0 || coord3Step >= coord4Step {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex: coord4Step, Invariant: "I18", Metric: "producer_ordering",
			Observed:     fmt.Sprintf("coord3_step=%d coord4_step=%d", coord3Step, coord4Step),
			Allowed:      "coord3_step<coord4_step",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires coord 3 wait park strictly before coord 4 post-worker wake",
		})
	}
	if len(workerTurnsBySess) != 3 {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex: 0, Invariant: "I18", Metric: "producer_ordering",
			Observed:     fmt.Sprintf("distinct_worker_sessions=%d", len(workerTurnsBySess)),
			Allowed:      "distinct_worker_sessions=3",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires exactly 3 distinct worker sessions",
		})
	}
	for sessID, steps := range workerTurnsBySess {
		if sessID == "" || len(steps) != 2 || steps[0] >= steps[1] {
			out = append(out, PC11ReferenceCeilingViolation{
				StepIndex: 0, Invariant: "I18", Metric: "producer_ordering",
				Observed:     fmt.Sprintf("session=%q turns=%v", sessID, steps),
				Allowed:      "non_empty_session_with_2_ordered_turns",
				PrimaryCause: "producer_order_violated",
				Detail:       fmt.Sprintf("worker session %q must complete 2 strictly ordered turns", sessID),
			})
		}
		for _, wStep := range steps {
			if coord2Step == 0 || wStep <= coord2Step {
				out = append(out, PC11ReferenceCeilingViolation{
					StepIndex: wStep, Invariant: "I18", Metric: "producer_ordering",
					Observed:     fmt.Sprintf("worker_step=%d coord2_step=%d", wStep, coord2Step),
					Allowed:      fmt.Sprintf("worker_step>%d", coord2Step),
					PrimaryCause: "producer_order_violated",
					Detail:       fmt.Sprintf("worker session %q exchange at step %d occurred before coord 2 dispatch at step %d", sessID, wStep, coord2Step),
				})
			}
			if coord4Step > 0 && wStep >= coord4Step {
				out = append(out, PC11ReferenceCeilingViolation{
					StepIndex: wStep, Invariant: "I18", Metric: "producer_ordering",
					Observed:     fmt.Sprintf("worker_step=%d coord4_step=%d", wStep, coord4Step),
					Allowed:      fmt.Sprintf("worker_step<%d", coord4Step),
					PrimaryCause: "producer_order_violated",
					Detail:       fmt.Sprintf("worker session %q exchange at step %d occurred at or after coord 4 wake at step %d", sessID, wStep, coord4Step),
				})
			}
		}
	}
	return out
}

type pc11OracleEvalState struct {
	candObs                []CandidateStepObservation
	aggBins                promptcachesim.BillingBins
	volatileTailViolations int
	standingHits           int
	standingRequired       int
	historyHits            int
	historyRequired        int
	exchangesEvaluated     int
}

func evaluatePC11ReferenceCeilingWithPlan(
	receipt PairedCaptureReceipt,
	winSpec host48WindowSpec,
	routeKind string,
	plan pc11ScriptedWorkloadPlan,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
) PC11ReferenceCeilingCellReport {
	workload := receipt.Summary.Workload
	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	modelID := strings.TrimSpace(receipt.Summary.Model)
	profile := resolvePairedReplayProfile(routeKind, modelID, sched)
	if modelID == "" {
		modelID = profile.Model
	}

	report := PC11ReferenceCeilingCellReport{
		CellID:     cellID,
		Workload:   workload,
		WindowMode: winSpec.ID,
		Route:      routeKind,
		Model:      modelID,
		Violations: make([]PC11ReferenceCeilingViolation, 0),
	}

	requireExplicitCap := workload == "implementation_long" && winSpec.ID == "1m_explicit"
	for _, r := range validateReplaySummaryAgainstExpectedCell("candidate", receipt.Summary, cellID, workload, winSpec, routeKind, requireExplicitCap) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "cell_summary",
			Observed: r, Allowed: "valid_cell_metadata", PrimaryCause: "cell_summary_mismatch", Detail: r,
		})
	}
	for _, r := range validateReplayIndependentWorkloadCounts("candidate", workload, receipt) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "workload_counts",
			Observed: r, Allowed: "independent_workload_script", PrimaryCause: "workload_count_mismatch", Detail: r,
		})
	}
	if isSummaryContaminated(receipt.Summary) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "egress_isolation",
			Observed: fmt.Sprintf("blocked=%d", receipt.Summary.PostBootBlocked), Allowed: "0",
			PrimaryCause: "non_loopback_egress_detected", Detail: "candidate receipt recorded blocked non-loopback egress",
		})
	}
	for _, v := range validatePC11WorkloadOrdering(workload, receipt.Exchanges) {
		v.CellID = cellID
		report.Violations = append(report.Violations, v)
	}

	aligned := alignPC11PlanToCapturedExchanges(plan, receipt.Exchanges, modelID)
	refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(plan, aligned, profile, sched)
	state := replayPC11CandidateToOracle(&report, receipt, profile, counter, refSteps, tierBoundsByLID)
	oracleRep := EvaluateWorkloadCost(cellID, refSteps, state.candObs)
	populatePC11ReportFromOracle(&report, oracleRep, state, plan)
	report.Passed = len(report.Violations) == 0
	return report
}

func replayPC11CandidateToOracle(
	report *PC11ReferenceCeilingCellReport,
	receipt PairedCaptureReceipt,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	refSteps []WorkloadStepSpec,
	tierBoundsByLID map[string]pc11ReferenceTierBounds,
) pc11OracleEvalState {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	refByLID := make(map[string]WorkloadStepSpec, len(refSteps))
	for _, rs := range refSteps {
		refByLID[rs.LogicalID] = rs
	}

	state := pc11OracleEvalState{
		candObs: make([]CandidateStepObservation, 0, len(receipt.Exchanges)),
		aggBins: promptcachesim.BillingBins{WriteByTTL: make(map[time.Duration]int)},
	}
	authorizedStandingSysHashes := make(map[string][]string)
	var prevTS time.Time

	for i, ex := range receipt.Exchanges {
		stepNum := i + 1
		reqTime, envReasons := validateExchangeEnvelope(i, ex, receipt.Summary, profile, prevTS, clock.Now())
		for _, r := range envReasons {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Invariant: "I18", Metric: "exchange_envelope",
				Observed: r, Allowed: "valid_envelope", PrimaryCause: "envelope_integrity_violation", Detail: r,
			})
		}
		if !reqTime.IsZero() && (prevTS.IsZero() || !reqTime.Before(prevTS)) && len(envReasons) == 0 {
			prevTS = reqTime
		}

		parsed, err := parsePairedExchangeWire(ex, profile, counter)
		if err != nil {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Invariant: "I18", Metric: "wire_parse",
				Observed: err.Error(), Allowed: "valid_wire_json", PrimaryCause: "wire_parse_error", Detail: err.Error(),
			})
			continue
		}
		for _, v := range parsed.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				state.volatileTailViolations++
				report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
					CellID: report.CellID, StepIndex: stepNum, Invariant: "I10", Metric: "volatile_tail_marker",
					Observed: "1", Allowed: "0", PrimaryCause: "marker_covers_volatile_tail",
					Detail: fmt.Sprintf("exchange %d placed cache marker over volatile tail", stepNum),
				})
			}
		}

		ns := promptcachesim.Namespace{
			RouteID:        ex.RouteID,
			Endpoint:       ex.Host,
			Model:          parsed.Model,
			AccountScope:   "candidate",
			WorkspaceScope: receipt.Summary.CellID,
		}
		simRes, err := sim.Simulate(promptcachesim.SimRequest{
			Namespace: ns,
			Profile:   profile,
			Counter:   counter,
			Parsed:    parsed,
			Timing: promptcachesim.RequestTiming{
				Start:    reqTime,
				Access:   reqTime,
				Publish:  reqTime.Add(10 * time.Millisecond),
				Complete: reqTime.Add(20 * time.Millisecond),
			},
		})
		if err != nil {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Invariant: "I10", Metric: "simulator_replay",
				Observed: err.Error(), Allowed: "ok", PrimaryCause: "simulate_error", Detail: err.Error(),
			})
			continue
		}

		bounds := tierBoundsByLID[ex.LogicalID]
		if bounds.streamKey != "" && (len(authorizedStandingSysHashes[bounds.streamKey]) == 0 || bounds.authorizedStandingTransition) {
			authorizedStandingSysHashes[bounds.streamKey] = pc11LeadingSystemHashes(parsed)
		}
		bounds.authorizedStandingSystemHashes = authorizedStandingSysHashes[bounds.streamKey]
		tierHits := extractPC11TierHits(simRes.Intervals, parsed, profile, bounds)
		if rs, ok := refByLID[ex.LogicalID]; ok {
			for _, reqTier := range rs.RequiredTierHits {
				switch reqTier {
				case "standing":
					state.standingRequired++
					if tierHits["standing"] {
						state.standingHits++
					}
				case "history":
					state.historyRequired++
					if tierHits["history"] {
						state.historyHits++
					}
				default:
				}
			}
		}

		state.candObs = append(state.candObs, CandidateStepObservation{
			LogicalID:                   ex.LogicalID,
			AttemptIndex:                1,
			StepIndex:                   stepNum,
			CallID:                      ex.LogicalID,
			ProducerKind:                modelcall.SessionProducerKind(ex.Producer),
			Route:                       ex.Route,
			Model:                       parsed.Model,
			Bins:                        simRes.Bins,
			TierHits:                    tierHits,
			WrittenEligibleContentUnits: simRes.Bins.TotalWrites(),
			SerializedInputTokens:       simRes.Bins.TotalInput,
		})

		state.exchangesEvaluated++
		state.aggBins.TotalInput += simRes.Bins.TotalInput
		state.aggBins.Read += simRes.Bins.Read
		state.aggBins.Uncached += simRes.Bins.Uncached
		for ttl, n := range simRes.Bins.WriteByTTL {
			state.aggBins.WriteByTTL[ttl] += n
		}
		clock.Advance(2 * time.Second)
	}
	return state
}

func populatePC11ReportFromOracle(
	report *PC11ReferenceCeilingCellReport,
	oracle WorkloadCostReport,
	state pc11OracleEvalState,
	plan pc11ScriptedWorkloadPlan,
) {
	for _, v := range oracle.Violations {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID:       report.CellID,
			StepIndex:    v.StepIndex,
			Invariant:    v.Invariant,
			Metric:       v.Cause,
			Observed:     v.Units,
			Allowed:      v.Allowance,
			PrimaryCause: v.Cause,
			Detail:       v.Detail,
		})
	}

	cpList := make([]PC11ReferenceCheckpointCost, 0, len(oracle.Checkpoints))
	for _, cp := range oracle.Checkpoints {
		cpList = append(cpList, PC11ReferenceCheckpointCost{
			Checkpoint:    cp.Checkpoint,
			StepIndex:     cp.StepIndex,
			CandidateCost: encodeReplayRational(cp.CandidateCost.BaseEquivalent, 4),
			ReferenceCost: encodeReplayRational(cp.ReferenceCost.BaseEquivalent, 4),
			WithinCeiling: cp.WithinCeiling,
		})
	}

	writeByTTL := make(map[string]int, len(state.aggBins.WriteByTTL))
	for ttl, n := range state.aggBins.WriteByTTL {
		if n > 0 {
			writeByTTL[ttl.String()] = n
		}
	}

	report.Observed = PC11ReferenceObserved{
		TotalCost:             encodeReplayRational(oracle.CandidateTotal.BaseEquivalent, 4),
		ReadRatio:             formatRatFloat(oracle.ReadExpectation.ObservedRatio),
		ReadNotApplicable:     oracle.ReadExpectation.NotApplicable,
		WriteAmp:              formatRatFloat(oracle.Amplification.Ratio),
		WriteAmpNotApplicable: oracle.Amplification.NotApplicable,
		Bins: PairedReplayTokenBins{
			TotalInput: state.aggBins.TotalInput,
			Read:       state.aggBins.Read,
			WriteTotal: state.aggBins.TotalWrites(),
			WriteByTTL: writeByTTL,
			Uncached:   state.aggBins.Uncached,
		},
		CheckpointCosts:             cpList,
		StandingTierHits:            state.standingHits,
		StandingTierRequired:        state.standingRequired,
		HistoryTierHits:             state.historyHits,
		HistoryTierRequired:         state.historyRequired,
		VolatileTailViolations:      state.volatileTailViolations,
		ExchangesEvaluated:          state.exchangesEvaluated,
		EligibleStandingDemandTotal: oracle.ReadExpectation.EligibleStandingDemand,
		EligibleHistoryDemandTotal:  oracle.ReadExpectation.EligibleHistoryDemand,
	}

	report.Allowed = PC11ReferenceAllowed{
		TotalCeiling:              encodeReplayRational(oracle.ReferenceTotal.BaseEquivalent, 4),
		CheckpointCeilings:        cpList,
		ReadFloorTokens:           oracle.ReadExpectation.ReferenceReadFloor,
		ReadFloorRatio:            formatRatFloat(oracle.ReadExpectation.ExpectedRatio),
		MaxWriteAmpRatio:          "1.0000",
		MaxVolatileTailViolations: 0,
		MaxForegroundInputTokens:  plan.inputs.MaxForegroundInputTokens,
		AuthorizedCutCount:        plan.authorizedCutCount,
		FirstAuthorizedCutStep:    plan.firstAuthorizedCutStep,
		AuthorizedCutSteps:        plan.authorizedCutSteps,
		DerivationInputs:          plan.inputs,
	}
}

// TestPC11IndependentReferenceCeilingsFromEnv replays all 48 candidate JSONL
// captures from PW_PAIRED_CANDIDATE_DIR against the independent PC03/PC10
// scripted residency and EvaluateWorkloadCost oracle. When the env var is
// unset, it returns cleanly so normal unit test runs skip env-gated replay.
func TestPC11IndependentReferenceCeilingsFromEnv(t *testing.T) {
	candDir := strings.TrimSpace(os.Getenv("PW_PAIRED_CANDIDATE_DIR"))
	if candDir == "" {
		return
	}
	pc11InstallScopedAnchorRegistry(t)

	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})

	entries, err := filepath.Glob(filepath.Join(candDir, "*.jsonl"))
	testutil.FailErr(t, "glob candidate captures", err)
	sort.Strings(entries)
	seenCellFile := make(map[string]string, len(entries))
	for _, p := range entries {
		rec, loadErr := LoadPairedCaptureReceipt(p)
		if loadErr != nil {
			t.Fatalf("load candidate capture %q: %v", p, loadErr)
		}
		if prev, dup := seenCellFile[rec.Summary.CellID]; dup {
			t.Fatalf("duplicate candidate capture for cell %q: %q and %q", rec.Summary.CellID, prev, p)
		}
		seenCellFile[rec.Summary.CellID] = p
	}

	expectedCells := len(host48Workloads) * len(host48WindowSpecs) * len(host48Routes)
	report := PC11ReferenceCeilingReport{
		EvidenceLabel:     replayEvidenceLabel,
		TariffLabel:       replayTariffLabel,
		CounterLabel:      replayCounterLabel,
		CounterIdentity:   counter.Identity,
		PriceScheduleName: sched.Name,
		CandidateDir:      candDir,
		ExpectedCells:     expectedCells,
		Cells:             make([]PC11ReferenceCeilingCellReport, 0, expectedCells),
	}

	var failedSummaries []string
	for _, workload := range host48Workloads {
		for _, winSpec := range host48WindowSpecs {
			for _, routeKind := range host48Routes {
				cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
				path := filepath.Join(candDir, pairedCaptureFileName(workload, winSpec.ID, routeKind))
				receipt, loadErr := LoadPairedCaptureReceipt(path)
				if loadErr != nil {
					cellRep := PC11ReferenceCeilingCellReport{
						CellID: cellID, Workload: workload, WindowMode: winSpec.ID, Route: routeKind, Passed: false,
						Violations: []PC11ReferenceCeilingViolation{{
							CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "candidate_capture",
							Observed: "missing_or_unreadable", Allowed: "present",
							PrimaryCause: "missing_candidate_cell", Detail: loadErr.Error(),
						}},
					}
					report.Cells = append(report.Cells, cellRep)
					report.FailedCells++
					failedSummaries = append(failedSummaries, fmt.Sprintf("%s: %s", cellID, loadErr.Error()))
					continue
				}
				manifest, manErr := lookupAllowanceManifest(manifests, workload, winSpec.ID)
				testutil.FailErr(t, "lookupAllowanceManifest", manErr)
				modelID := strings.TrimSpace(receipt.Summary.Model)
				profile := resolvePairedReplayProfile(routeKind, modelID, sched)
				if modelID == "" {
					modelID = profile.Model
				}
				plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
					workload, winSpec, routeKind, modelID, cfg, manifest, profile, sched, counter,
				)
				testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest", planErr)
				cellRep := evaluatePC11ReferenceCeilingWithPlan(receipt, winSpec, routeKind, plan, sched, counter)
				report.Cells = append(report.Cells, cellRep)
				if cellRep.Passed {
					report.PassedCells++
				} else {
					report.FailedCells++
					for _, v := range cellRep.Violations {
						failedSummaries = append(failedSummaries, fmt.Sprintf("%s step=%d [%s/%s] observed=%s allowed=%s (%s)",
							v.CellID, v.StepIndex, v.Invariant, v.PrimaryCause, v.Observed, v.Allowed, v.Detail))
					}
				}
			}
		}
	}
	report.EvaluatedCells = len(report.Cells)

	if outPath := strings.TrimSpace(os.Getenv("PW_REFERENCE_CEILING_REPORT_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_REFERENCE_CEILING_REPORT_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		raw, marshalErr := json.MarshalIndent(report, "", "  ")
		testutil.FailErr(t, "marshal reference ceiling report", marshalErr)
		testutil.FailErr(t, "write PW_REFERENCE_CEILING_REPORT_OUT", os.WriteFile(outPath, append(raw, '\n'), 0o600))
	}

	t.Logf("PC11 Independent Reference Ceilings: evaluated=%d/%d passed=%d failed=%d",
		report.EvaluatedCells, report.ExpectedCells, report.PassedCells, report.FailedCells)

	if report.EvaluatedCells != expectedCells || report.FailedCells > 0 {
		t.Fatalf("PC11 independent reference ceiling gate failed (%d/%d passed, %d failed):\n%s",
			report.PassedCells, report.ExpectedCells, report.FailedCells, strings.Join(failedSummaries, "\n"))
	}
}

const (
	pc11SyntheticStandingTokens = 4992 // 39 * 128 exact OpenAI block multiple and >2048 Anthropic min
	pc11SyntheticTurnTokens     = 128  // exact 128-token block
	pc11SyntheticTailTokens     = 2
	pc11SyntheticTitleTokens    = 9
)

type pc11SyntheticMutator struct {
	mutateStanding    func(coordStep int, standing string) string
	mutateHistory     func(coordStep int, history []string) []string
	extraTail         func(coordStep int) string
	omitHistoryMarker func(coordStep int) bool
}

func stripAnthropicHistoryCacheControl(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var payload map[string]any
	testutil.FailErr(t, "unmarshal anthropic wire payload", json.Unmarshal(raw, &payload))
	if msgs, ok := payload["messages"].([]any); ok {
		for _, m := range msgs {
			msgMap, ok := m.(map[string]any)
			if !ok {
				continue
			}
			blocks, ok := msgMap["content"].([]any)
			if !ok {
				continue
			}
			for _, b := range blocks {
				if bMap, ok := b.(map[string]any); ok {
					delete(bMap, "cache_control")
				}
			}
		}
	}
	out, err := json.Marshal(payload)
	testutil.FailErr(t, "marshal stripped anthropic wire payload", err)
	return out
}

func buildPC11SyntheticReviewShortPlan(
	winSpec host48WindowSpec,
	routeKind, modelID string,
	manifest AllowanceManifest,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
) pc11ScriptedWorkloadPlan {
	coordAllow, _ := findProducerAllowance(manifest.SendInventory, modelcall.ProducerCoordinator)
	physicalResidual := max(0, manifest.Window.PhysicalWindowTokens-manifest.Window.ExpectedOutputReserve-manifest.Window.ExpectedHeadroom)
	inputs := PC11ReferenceDerivationInputs{
		Workload:                     "review_short",
		WindowMode:                   winSpec.ID,
		Route:                        routeKind,
		Model:                        modelID,
		TariffName:                   sched.Name,
		PhysicalWindowTokens:         manifest.Window.PhysicalWindowTokens,
		EffectiveLiveBudgetTokens:    manifest.Window.EffectiveLiveBudgetTokens,
		MaxForegroundInputTokens:     coordAllow.MaxInputTokensPerSend,
		PhysicalResidualTokens:       physicalResidual,
		FramingAllowanceTokens:       0,
		ScriptedStandingTokens:       pc11SyntheticStandingTokens,
		ScriptedStandingDriverTokens: pc11SyntheticStandingTokens,
		ScriptedVolatileTailTokens:   pc11SyntheticTailTokens,
		MaxLiveHistoryRows:           history.UncompactedLimit,
		MinEligiblePrefixTokens:      profile.Bounds.MinEligible,
		ExpectedCoordCalls:           40,
		ExpectedWorkerCalls:          0,
		ExpectedMinUtilityCalls:      1,
	}
	steps := make([]pc11ScriptedStepSpec, 0, 41)
	for step := 1; step <= 40; step++ {
		steps = append(steps, pc11ScriptedStepSpec{
			producer:                modelcall.ProducerCoordinator,
			occurrenceIndex:         step,
			streamKey:               "coordinator",
			checkpoint:              pc11CheckpointLabel("review_short", string(modelcall.ProducerCoordinator), step, 0),
			standingWriteCapTokens:  pc11SyntheticStandingTokens,
			minStableStandingTokens: pc11SyntheticStandingTokens,
			newHistoryCapTokens:     pc11SyntheticTurnTokens,
			minStableHistoryPerTurn: pc11SyntheticTurnTokens,
			volatileTailTokens:      pc11SyntheticTailTokens,
			stepGap:                 2 * time.Second,
		})
	}
	steps = append(steps, pc11ScriptedStepSpec{
		producer:               modelcall.ProducerSessionTitle,
		occurrenceIndex:        1,
		streamKey:              "session_title|1",
		framingAllowanceTokens: pc11SyntheticTitleTokens,
		stepGap:                2 * time.Second,
	})
	return pc11ScriptedWorkloadPlan{inputs: inputs, steps: steps}
}

func makeSyntheticCoordinatorReceipt(
	t *testing.T,
	workload string,
	coordCalls, filesRead int,
	writeVerified bool,
	winSpec host48WindowSpec,
	routeKind string,
	standingTokens int,
	turnTokensForStep func(step int) int,
	mut pc11SyntheticMutator,
) PairedCaptureReceipt {
	t.Helper()
	modelID := "claude-sonnet-4-6"
	path := "/v1/messages"
	hasVolatileTail := true
	if routeKind == "automatic_prefix" {
		modelID = "gpt-5.4"
		path = "/v1/chat/completions"
		hasVolatileTail = false
	}

	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	routeID := fmt.Sprintf("pc03-h48-%s-%s-%s", workload, winSpec.ID, routeKind)
	baseStanding := strings.Repeat("abcdefgh", standingTokens/2)
	baseTime := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	exchanges := make([]PairedCapturedExchange, 0, coordCalls+1)
	history := make([]string, 0, coordCalls)
	for step := 1; step <= coordCalls; step++ {
		toks := turnTokensForStep(step)
		turnPrefix := fmt.Sprintf("turn-%03d ", step)
		padLen := max(0, toks*4-len(turnPrefix))
		history = append(history, turnPrefix+strings.Repeat("x", padLen))

		standing := baseStanding
		if mut.mutateStanding != nil {
			standing = mut.mutateStanding(step, standing)
		}
		stepHistory := append([]string(nil), history...)
		if mut.mutateHistory != nil {
			stepHistory = mut.mutateHistory(step, stepHistory)
		}
		tail := fmt.Sprintf("tail-%03d", step)
		if mut.extraTail != nil {
			if extra := mut.extraTail(step); extra != "" {
				tail += " " + extra
			}
		}

		var body json.RawMessage
		if routeKind == "automatic_prefix" {
			body = buildOpenAIWireJSON(t, modelID, standing, stepHistory, tail)
		} else {
			body = buildAnthropicWireJSONForModel(t, modelID, standing, stepHistory, tail, false)
			if mut.omitHistoryMarker != nil && mut.omitHistoryMarker(step) {
				body = stripAnthropicHistoryCacheControl(t, body)
			}
		}
		exchanges = append(exchanges, PairedCapturedExchange{
			Sequence:        step,
			Timestamp:       baseTime.Add(time.Duration(step) * 2 * time.Second).Format(time.RFC3339Nano),
			Method:          "POST",
			Path:            path,
			Route:           "POST " + path,
			RouteID:         routeID,
			Model:           modelID,
			Producer:        string(modelcall.ProducerCoordinator),
			LogicalID:       fmt.Sprintf("boot1:coord-%03d", step),
			SessionID:       "sess-" + workload,
			StepIndex:       step,
			Host:            "127.0.0.1:9999",
			RemoteAddr:      "127.0.0.1:9999",
			Headers:         map[string][]string{"Content-Type": {"application/json"}},
			RawBody:         body,
			StatusCode:      200,
			HasVolatileTail: hasVolatileTail,
		})
	}

	var titleBody json.RawMessage
	if routeKind == "automatic_prefix" {
		titleBody = buildOpenAIWireJSON(t, modelID, "generate session title", []string{"review request"}, "title")
	} else {
		titleBody = buildAnthropicWireJSONForModel(t, modelID, "generate session title", []string{"review request"}, "title", false)
	}
	exchanges = append(exchanges, PairedCapturedExchange{
		Sequence:        coordCalls + 1,
		Timestamp:       baseTime.Add(time.Duration(coordCalls+1) * 2 * time.Second).Format(time.RFC3339Nano),
		Method:          "POST",
		Path:            path,
		Route:           "POST " + path,
		RouteID:         routeID,
		Model:           modelID,
		Producer:        string(modelcall.ProducerSessionTitle),
		Purpose:         "session_title",
		LogicalID:       "boot1:title-001",
		SessionID:       "sess-" + workload,
		StepIndex:       coordCalls + 1,
		Host:            "127.0.0.1:9999",
		RemoteAddr:      "127.0.0.1:9999",
		Headers:         map[string][]string{"Content-Type": {"application/json"}},
		RawBody:         titleBody,
		StatusCode:      200,
		HasVolatileTail: hasVolatileTail,
	})

	return PairedCaptureReceipt{
		Summary: PairedCaptureSummary{
			CellID:           cellID,
			Workload:         workload,
			WindowMode:       winSpec.ID,
			WindowTokens:     winSpec.WindowTokens,
			WindowSource:     winSpec.WindowSource,
			Route:            routeKind,
			RouteID:          routeID,
			Model:            modelID,
			DeciderMode:      candidatePairedDeciderMode,
			Outcome:          "complete",
			TotalExchanges:   len(exchanges),
			CoordinatorCalls: coordCalls,
			WorkerCalls:      0,
			UtilityCalls:     1,
			FirstCoordTools:  1,
			Completion: PairedCompletionEvidence{
				FilesRead:            filesRead,
				WriteVerified:        writeVerified,
				RecallStep1IndexOK:   true,
				RecallStep2RecordOK:  true,
				RecallSentinelOnWire: true,
				RecallSourceVerified: true,
			},
		},
		Exchanges: exchanges,
	}
}

func hasPC11Violation(
	violations []PC11ReferenceCeilingViolation,
	invariant, cause string,
	step int,
) bool {
	for _, v := range violations {
		if (invariant == "" || v.Invariant == invariant) &&
			(cause == "" || v.PrimaryCause == cause) &&
			(step == 0 || v.StepIndex == step) {
			return true
		}
	}
	return false
}

func assertFixedPC11Allowed(t *testing.T, control, mutated PC11ReferenceAllowed) {
	t.Helper()
	stripObserved := func(a PC11ReferenceAllowed) PC11ReferenceAllowed {
		cp := make([]PC11ReferenceCheckpointCost, len(a.CheckpointCeilings))
		for i, c := range a.CheckpointCeilings {
			cp[i] = PC11ReferenceCheckpointCost{
				Checkpoint:    c.Checkpoint,
				StepIndex:     c.StepIndex,
				ReferenceCost: c.ReferenceCost,
			}
		}
		a.CheckpointCeilings = cp
		return a
	}
	wantJSON, err := json.Marshal(stripObserved(control))
	testutil.FailErr(t, "marshal control allowed", err)
	gotJSON, err := json.Marshal(stripObserved(mutated))
	testutil.FailErr(t, "marshal mutated allowed", err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("reference Allowed drifted under candidate mutation:\n got=%s\nwant=%s", gotJSON, wantJSON)
	}
}

func pc11PlanCoordTurnTokenLookup(plan pc11ScriptedWorkloadPlan) func(step int) int {
	byStep := make(map[int]int, plan.inputs.ExpectedCoordCalls)
	for _, s := range plan.steps {
		if s.producer == modelcall.ProducerCoordinator {
			byStep[s.occurrenceIndex] = s.newHistoryCapTokens
		}
	}
	return func(step int) int {
		if n, ok := byStep[step]; ok && n > 0 {
			return n
		}
		return pc11SyntheticTurnTokens
	}
}

func runPC11MutationSuiteForPlan(
	t *testing.T,
	winSpec host48WindowSpec,
	routeKind string,
	plan pc11ScriptedWorkloadPlan,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
	strictCostCheck bool,
) {
	t.Helper()
	turnFn := pc11PlanCoordTurnTokenLookup(plan)
	makeRec := func(mut pc11SyntheticMutator) PairedCaptureReceipt {
		return makeSyntheticCoordinatorReceipt(t, "review_short", 40, 37, false, winSpec, routeKind, pc11SyntheticStandingTokens, turnFn, mut)
	}
	control := makeRec(pc11SyntheticMutator{})
	controlRep := evaluatePC11ReferenceCeilingWithPlan(control, winSpec, routeKind, plan, sched, counter)
	if !controlRep.Passed || len(controlRep.Violations) != 0 {
		t.Fatalf("%s clean control receipt failed reference ceiling gate: %+v", routeKind, controlRep.Violations)
	}

	t.Run("replace_early_retained_history_without_cut", func(t *testing.T) {
		mutated := makeRec(pc11SyntheticMutator{
			mutateHistory: func(step int, h []string) []string {
				if step == 20 && len(h) > 0 {
					const marker = "rewritten-early-history-"
					if len(h[0]) > len(marker) {
						h[0] = marker + h[0][len(marker):]
					} else {
						h[0] = marker
					}
				}
				return h
			},
		})
		rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
		assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
		if rep.Passed {
			t.Fatalf("expected unauthorized replacement of early retained history at step 20 to fail")
		}
		if !hasPC11Violation(rep.Violations, "I12", "missing_tier_hit", 20) {
			t.Fatalf("expected I12/missing_tier_hit at step 20, got %+v", rep.Violations)
		}
		if strictCostCheck && !hasPC11Violation(rep.Violations, "I18", "cumulative_cost_exceeded", 20) {
			t.Fatalf("expected I18/cumulative_cost_exceeded at step 20, got %+v", rep.Violations)
		}
	})

	t.Run("extra_unauthorized_history_item_within_cap", func(t *testing.T) {
		extraItem := strings.Repeat("unauthorized_hist ", 256) // ~1,152 tokens, well under 98,304 live cap
		mutated := makeRec(pc11SyntheticMutator{
			mutateHistory: func(step int, h []string) []string {
				if step == 15 {
					return append(h, extraItem)
				}
				return h
			},
		})
		rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
		assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
		if rep.Passed {
			t.Fatalf("expected extra unauthorized history item at step 15 to fail")
		}
		if routeKind == "direct_claude" {
			if !hasPC11Violation(rep.Violations, "I11", "physical_amplification_exceeded", 15) {
				t.Fatalf("expected I11/physical_amplification_exceeded at step 15, got %+v", rep.Violations)
			}
		} else if !hasPC11Violation(rep.Violations, "I10", "uncached_surplus", 15) {
			t.Fatalf("expected I10/uncached_surplus at step 15, got %+v", rep.Violations)
		}
	})

	t.Run("extra_uncached_chunk_within_input_cap", func(t *testing.T) {
		chunk := strings.Repeat("extra_uncached_chunk ", 400) // ~2,100 tokens, well under 98,304 live cap
		mutated := makeRec(pc11SyntheticMutator{
			extraTail: func(step int) string {
				if step == 10 {
					return chunk
				}
				return ""
			},
		})
		rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
		assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
		if rep.Passed {
			t.Fatalf("expected extra uncached chunk at step 10 to fail")
		}
		if !hasPC11Violation(rep.Violations, "I10", "uncached_surplus", 10) {
			t.Fatalf("expected I10/uncached_surplus at step 10, got %+v", rep.Violations)
		}
	})

	if routeKind == "direct_claude" {
		t.Run("missing_eligible_history_tier_amid_high_reads", func(t *testing.T) {
			mutated := makeRec(pc11SyntheticMutator{
				omitHistoryMarker: func(step int) bool { return step == 20 },
			})
			rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
			assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
			if rep.Passed {
				t.Fatalf("expected missing history tier at step 20 to fail gate")
			}
			if !hasPC11Violation(rep.Violations, "I12", "missing_tier_hit", 20) {
				t.Fatalf("expected I12/missing_tier_hit at step 20, got %+v", rep.Violations)
			}
		})

		t.Run("excess_warm_writes_beyond_authorized_content", func(t *testing.T) {
			mutated := makeRec(pc11SyntheticMutator{
				mutateStanding: func(step int, standing string) string {
					if step == 15 {
						return "mutated-warm-standing " + standing
					}
					return standing
				},
			})
			rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
			assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
			if rep.Passed {
				t.Fatalf("expected excess warm writes at step 15 to fail gate")
			}
			if !hasPC11Violation(rep.Violations, "I11", "physical_amplification_exceeded", 15) {
				t.Fatalf("expected I11/physical_amplification_exceeded at step 15, got %+v", rep.Violations)
			}
			if !hasPC11Violation(rep.Violations, "I10", "write_ttl_mismatch", 15) {
				t.Fatalf("expected I10/write_ttl_mismatch at step 15, got %+v", rep.Violations)
			}
		})
	}
}

// TestPC11IndependentReferenceCeilingMutationRejected verifies that both the
// exact synthetic scripted plan AND the production
// buildPC11ScriptedWorkloadPlanFromManifest path keep Allowed reference
// ceilings bit-for-bit fixed across all candidate mutations on both
// direct_claude and automatic_prefix routes, enforce non-degenerate cut
// schedules on constrained 32k_auto windows (rejecting pre-cut history
// rewrites), and reject worker_fanout causal ordering violations.
func TestPC11IndependentReferenceCeilingMutationRejected(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	manifest, err := lookupAllowanceManifest(manifests, "review_short", "131k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})
	winSpec := host48WindowSpec{
		ID:           "131k_auto",
		WindowTokens: 131072,
		WindowSource: compaction.WindowSourceAuto,
	}

	for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
		modelID := "claude-sonnet-4-6"
		if routeKind == "automatic_prefix" {
			modelID = "gpt-5.4"
		}
		profile := resolvePairedReplayProfile(routeKind, modelID, sched)

		t.Run("exact_script/"+routeKind, func(t *testing.T) {
			plan := buildPC11SyntheticReviewShortPlan(winSpec, routeKind, modelID, manifest, profile, sched)
			runPC11MutationSuiteForPlan(t, winSpec, routeKind, plan, sched, counter, true)
		})

		t.Run("production_manifest_plan/"+routeKind, func(t *testing.T) {
			plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
				"review_short", winSpec, routeKind, modelID, cfg, manifest, profile, sched, counter,
			)
			testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest", planErr)
			runPC11MutationSuiteForPlan(t, winSpec, routeKind, plan, sched, counter, false)
		})
	}

	t.Run("constrained_32k_auto_pre_cut_history_rewrite", func(t *testing.T) {
		win32k := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
		man32k, manErr := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
		testutil.FailErr(t, "lookupAllowanceManifest implementation_long/32k_auto", manErr)
		for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
			t.Run(routeKind, func(t *testing.T) {
				modelID := "claude-sonnet-4-6"
				if routeKind == "automatic_prefix" {
					modelID = "gpt-5.4"
				}
				profile := resolvePairedReplayProfile(routeKind, modelID, sched)
				plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
					"implementation_long", win32k, routeKind, modelID, cfg, man32k, profile, sched, counter,
				)
				testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest 32k_auto", planErr)

				// Derive expected first compaction/overflow independently from the
				// declared compaction.yaml + working_set + request_fit policy.
				compPolicy, polErr := pc11LoadDeclaredCompactionPolicy(cfg)
				testutil.FailErr(t, "pc11LoadDeclaredCompactionPolicy", polErr)
				configuredHardCeiling := man32k.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
				hardCeiling := configuredHardCeiling
				targetTokens := man32k.Window.EffectiveLiveBudgetTokens * compPolicy.targetTokensPct / 100
				wsAllocRows, wsAllocTokens := pc11ActiveWorkingSetAlloc(man32k.Window.EffectiveLiveBudgetTokens, hardCeiling, targetTokens)
				src32k, srcErr := measurePC11ExecutableScriptedSources("implementation_long", "32k_auto", routeKind, cfg, profile, counter)
				if srcErr != nil {
					t.Fatalf("measure scripted sources for %s: %v", routeKind, srcErr)
				}
				fitFrameBase := min(src32k.fitStandingPromptOnly+src32k.fitPreHistoryAgentsMD+src32k.coordFitToolsOnly, plan.inputs.MaxForegroundInputTokens) + src32k.fitVolatileTailBase + src32k.fitTurnStatePending
				expectedFirstCut := 0
				var simTurns []pc11HistTurn
				accHist := 0
				accFitHist := 0
				accHistCap := 0
				accRows := 0
				wsStart := 0
				prevRep := 0
				prevTrans := 0
				for _, ps := range plan.steps {
					if ps.producer != modelcall.ProducerCoordinator {
						continue
					}
					stepRows := pc11ScriptedStepInputRows("implementation_long", ps.occurrenceIndex)
					if len(simTurns) > 1 {
						wsStart = pc11AdvanceWorkingSetStart(simTurns, wsStart, wsAllocRows, wsAllocTokens)
					}
					calActive := ps.occurrenceIndex > 1
					stepBind := ps.newHistoryBindingTokens
					if stepBind <= 0 {
						stepBind = ps.newHistoryCapTokens
					}
					stepFitBind := ps.newHistoryFitBindingTokens
					if stepFitBind <= 0 {
						stepFitBind = stepBind
					}
					frameMsgCnt := 6 // standing + procedures + agentsMDIndex + preHistoryAgentsMD + board + activeWorkflow
					if src32k.fitTurnStatePending > 0 {
						frameMsgCnt++
					}
					stepTCDelta := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", ps.occurrenceIndex, plan.inputs.ExpectedCoordCalls, max(1, ps.occurrenceIndex-1))
					totalMsgs := accRows + stepRows
					toolCallMsgs := 0
					histTCDelta := 0
					for _, st := range simTurns {
						if st.reqEstTCDelta > 0 {
							toolCallMsgs++
							histTCDelta += st.reqEstTCDelta
						}
					}
					if stepTCDelta > 0 {
						toolCallMsgs++
						histTCDelta += stepTCDelta
					}
					histOver := totalMsgs*16 + (totalMsgs - toolCallMsgs) + histTCDelta
					fgFit, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
						calActive, fitFrameBase, accFitHist, stepFitBind, hardCeiling, plan.inputs.PhysicalResidualTokens,
						man32k.Window.PhysicalWindowTokens, man32k.Window.ExpectedHeadroom, man32k.Window.ExpectedOutputReserve,
						prevRep, prevTrans, src32k.coordFitToolsOnly, frameMsgCnt*17, histOver, 0,
					)
					workingTok := accHist + stepBind
					workingRowCnt := accRows + stepRows
					budgetEst := pc11BackgroundBudgetTokens(calActive, workingTok, prevRep, prevTrans, man32k.Window.EffectiveLiveBudgetTokens)
					_, rowTrig, _, bgElig := pc11DeclaredCompactionTrigger(
						budgetEst, man32k.Window.EffectiveLiveBudgetTokens, hardCeiling,
						workingRowCnt+2, workingRowCnt+2, plan.inputs.MaxLiveHistoryRows, compPolicy,
					)
					if ps.occurrenceIndex == 1 {
						bgElig = false
					}
					adoptBg := false
					if !fgFit && bgElig {
						_, adoptBg, _, _ = pc11EvaluateBackgroundCompactionAttempt(workingTok, workingRowCnt, targetTokens, rowTrig, simTurns, wsStart, compPolicy)
					}
					if fgFit || adoptBg {
						expectedFirstCut = ps.occurrenceIndex
						break
					}
					stepOAI := pc11ScriptedCoordinatorTurnOAIToolExtra("implementation_long", ps.occurrenceIndex, plan.inputs.ExpectedCoordCalls, src32k.occ)
					if ps.occurrenceIndex == 1 {
						simTurns = append(simTurns, pc11HistTurn{capTokens: ps.newHistoryCapTokens, minTokens: ps.minStableHistoryPerTurn, bindingTokens: stepBind, fitBindingTokens: stepFitBind, oaiToolExtra: stepOAI, reqEstTCDelta: stepTCDelta, rows: stepRows, isProtectedIntent: true})
					} else {
						simTurns = append(simTurns, pc11HistTurn{capTokens: ps.newHistoryCapTokens, minTokens: ps.minStableHistoryPerTurn, bindingTokens: stepBind, fitBindingTokens: stepFitBind, oaiToolExtra: stepOAI, reqEstTCDelta: stepTCDelta, rows: stepRows})
					}
					accHist += stepBind
					accFitHist += stepFitBind
					accHistCap += ps.newHistoryCapTokens
					accRows += stepRows
					oaiEx := 0
					if routeKind == "automatic_prefix" {
						// ps.newHistoryCapTokens already includes per-turn stepOAIToolExtra
						// on automatic_prefix, so add only the tool-schema wrapper delta here.
						oaiEx = src32k.openaiToolsWrapperDelta
					}
					prevTrans = src32k.fitStandingPromptOnly + src32k.fitPreHistoryAgentsMD + src32k.fitVolatileTailBase + src32k.fitTurnStatePending + accFitHist
					prevRep = plan.inputs.ScriptedStandingDriverTokens + ps.volatileTailTokens + accHistCap + oaiEx
				}
				if expectedFirstCut <= 2 || plan.firstAuthorizedCutStep != expectedFirstCut {
					t.Fatalf("implementation_long/32k_auto first_authorized_cut_step = %d, want scripted overflow step %d (>2)",
						plan.firstAuthorizedCutStep, expectedFirstCut)
				}
				if plan.authorizedCutCount <= 0 || plan.authorizedCutCount >= plan.inputs.ExpectedCoordCalls/2 {
					t.Fatalf("implementation_long/32k_auto authorized_cut_count = %d, want bounded positive count < %d",
						plan.authorizedCutCount, plan.inputs.ExpectedCoordCalls/2)
				}

				preCutStep := max(3, plan.firstAuthorizedCutStep/2)
				// Build a clean pre-cut prefix slice (session_title + coord steps 1..preCutStep)
				// and evaluate through the exact same oracle pipeline.
				subPlan := pc11ScriptedWorkloadPlan{
					inputs:                 plan.inputs,
					authorizedCutCount:     plan.authorizedCutCount,
					firstAuthorizedCutStep: plan.firstAuthorizedCutStep,
					steps:                  append([]pc11ScriptedStepSpec(nil), plan.steps[:preCutStep+1]...),
				}
				turnFn := pc11PlanCoordTurnTokenLookup(subPlan)
				standingTok := max(pc11SyntheticStandingTokens, ((plan.steps[1].minStableStandingTokens+127)/128)*128)
				base := makeSyntheticCoordinatorReceipt(t, "implementation_long", preCutStep, preCutStep, true, win32k, routeKind, standingTok, turnFn, pc11SyntheticMutator{})
				mutated := makeSyntheticCoordinatorReceipt(t, "implementation_long", preCutStep, preCutStep, true, win32k, routeKind, standingTok, turnFn, pc11SyntheticMutator{
					mutateHistory: func(step int, h []string) []string {
						if step == preCutStep && len(h) > 0 {
							const marker = "unauthorized-pre-cut-rewrite-"
							if len(h[0]) > len(marker) {
								h[0] = marker + h[0][len(marker):]
							} else {
								h[0] = marker
							}
						}
						return h
					},
				})
				evalSlice := func(rec PairedCaptureReceipt) PC11ReferenceCeilingCellReport {
					rep := PC11ReferenceCeilingCellReport{
						CellID: rec.Summary.CellID, Workload: rec.Summary.Workload, WindowMode: win32k.ID,
						Route: routeKind, Model: modelID, Violations: make([]PC11ReferenceCeilingViolation, 0),
					}
					aligned := alignPC11PlanToCapturedExchanges(subPlan, rec.Exchanges, modelID)
					refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(subPlan, aligned, profile, sched)
					state := replayPC11CandidateToOracle(&rep, rec, profile, counter, refSteps, tierBoundsByLID)
					oracleRep := EvaluateWorkloadCost(rep.CellID, refSteps, state.candObs)
					populatePC11ReportFromOracle(&rep, oracleRep, state, subPlan)
					rep.Passed = len(rep.Violations) == 0
					return rep
				}
				baseRep := evalSlice(base)
				if !baseRep.Passed || len(baseRep.Violations) != 0 {
					t.Fatalf("clean 32k_auto pre-cut control must pass with 0 violations, got: %+v", baseRep.Violations)
				}
				mutRep := evalSlice(mutated)
				assertFixedPC11Allowed(t, baseRep.Allowed, mutRep.Allowed)
				if mutRep.Passed {
					t.Fatalf("expected pre-cut history rewrite at step %d (< first_cut=%d) to fail", preCutStep, plan.firstAuthorizedCutStep)
				}
				if !hasPC11Violation(mutRep.Violations, "I12", "missing_tier_hit", preCutStep) {
					t.Fatalf("expected I12/missing_tier_hit for pre-cut history rewrite at step %d (< first_cut=%d), got %+v",
						preCutStep, plan.firstAuthorizedCutStep, mutRep.Violations)
				}
			})
		}
	})

	t.Run("worker_fanout_causal_ordering", func(t *testing.T) {
		valid := []PairedCapturedExchange{
			{Producer: string(modelcall.ProducerSessionTitle), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_a"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_b"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_c"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_a"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_b"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_c"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
		}
		if vs := validatePC11WorkloadOrdering("worker_fanout", valid); len(vs) != 0 {
			t.Fatalf("valid parked-then-woken worker_fanout schedule failed causal ordering: %+v", vs)
		}

		earlyWorker := append([]PairedCapturedExchange(nil), valid...)
		earlyWorker[1], earlyWorker[4] = earlyWorker[4], earlyWorker[1]
		if vs := validatePC11WorkloadOrdering("worker_fanout", earlyWorker); !hasPC11Violation(vs, "I18", "producer_order_violated", 0) {
			t.Fatalf("expected I18/producer_order_violated when worker precedes coord 2 dispatch, got %+v", vs)
		}

		earlyWake := append([]PairedCapturedExchange(nil), valid...)
		earlyWake[9], earlyWake[10] = earlyWake[10], earlyWake[9]
		if vs := validatePC11WorkloadOrdering("worker_fanout", earlyWake); !hasPC11Violation(vs, "I18", "producer_order_violated", 0) {
			t.Fatalf("expected I18/producer_order_violated when coord 4 wake precedes worker completion, got %+v", vs)
		}

		missingTurn := append([]PairedCapturedExchange(nil), valid[:11]...)
		if vs := validatePC11WorkloadOrdering("worker_fanout", missingTurn); !hasPC11Violation(vs, "I18", "producer_order_violated", 0) {
			t.Fatalf("expected I18/producer_order_violated when coord 5 closeout is missing, got %+v", vs)
		}
	})
}

// TestPC11AutomaticPrefixBlockAlignmentTierHits verifies both exact-standing
// block alignment and residue-safe unknown-standing block-crossing guarantees
// on automatic_prefix (just below, at, and above the 128-token block boundary),
// while preserving real warm history miss detection.
func TestPC11AutomaticPrefixBlockAlignmentTierHits(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := resolvePairedReplayProfile("automatic_prefix", "gpt-5.4", sched)
	// Unaligned standing: 5000 = 39*128 + 8 (aligned standing = 4992; next block boundary = 5120 at +120 history tokens).
	const standing = 5000
	parsed := &promptcachesim.ParsedRequest{
		Positions: []promptcachesim.WirePosition{
			{Section: promptcachesim.LocationSystem, Tokens: standing},
			{Section: promptcachesim.LocationMessages, Tokens: 512},
		},
		TotalTokens: standing + 512,
	}

	// Residue-safe unknown-standing guarantee: must require historyMin >= blockSize (128)
	// across ALL standing residues (including 128-aligned 4992 where +127 does NOT cross a block).
	if pc11AutomaticHistoryGuaranteesBlockCrossing(4992, 127, profile.Bounds.MinEligible, 128) {
		t.Fatal("unknown-residue guarantee must NOT require history when historyMin=127 < blockSize=128")
	}
	if !pc11AutomaticHistoryGuaranteesBlockCrossing(4992, 128, profile.Bounds.MinEligible, 128) {
		t.Fatal("unknown-residue guarantee must require history when historyMin=128 >= blockSize=128")
	}
	if !pc11AutomaticHistoryGuaranteesBlockCrossing(standing, 128, profile.Bounds.MinEligible, 128) {
		t.Fatal("unknown-residue guarantee must require history for unaligned standing when historyMin=128")
	}

	// 1. Exact standing just below block boundary (+119 history -> 5119 -> aligned 4992 <= 5000).
	if pc11AutomaticHistoryGuaranteesBlockCrossingExact(standing, 119, profile.Bounds.MinEligible, 128) {
		t.Fatal("expected +119 history past unaligned 5000 standing NOT to guarantee a block crossing")
	}
	hitsBelow := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 4992, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 119},
	)
	if !hitsBelow["standing"] || hitsBelow["history"] {
		t.Fatalf("below boundary hits = %+v, want standing=true history=false", hitsBelow)
	}

	// 2. Exact standing at block boundary (+120 history -> 5120 > 5000).
	if !pc11AutomaticHistoryGuaranteesBlockCrossingExact(standing, 120, profile.Bounds.MinEligible, 128) {
		t.Fatal("expected +120 history past unaligned 5000 standing to guarantee a block crossing at 5120")
	}
	hitsAt := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5120, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 120},
	)
	if !hitsAt["standing"] || !hitsAt["history"] {
		t.Fatalf("at boundary hits = %+v, want standing=true history=true", hitsAt)
	}
	// Real warm history miss at exact boundary (read stops at 4992 <= 5000).
	missAt := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 4992, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 120},
	)
	if !missAt["standing"] || missAt["history"] {
		t.Fatalf("real miss at boundary hits = %+v, want standing=true history=false", missAt)
	}

	// 3. Exact standing above block boundary (+256 history -> 5256 -> aligned 5248 > 5000).
	if !pc11AutomaticHistoryGuaranteesBlockCrossingExact(standing, 256, profile.Bounds.MinEligible, 128) {
		t.Fatal("expected +256 history past unaligned 5000 standing to guarantee a block crossing at 5248")
	}
	hitsAbove := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5248, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 256},
	)
	if !hitsAbove["standing"] || !hitsAbove["history"] {
		t.Fatalf("above boundary hits = %+v, want standing=true history=true", hitsAbove)
	}
	partialAbove := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5120, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 256},
	)
	if !partialAbove["standing"] || partialAbove["history"] {
		t.Fatalf("partial history read above boundary = %+v, want standing=true history=false", partialAbove)
	}

	// 4. Actual read past standing when minHistoryNeed didn't cross a block must NOT be disqualified.
	actualPastStanding := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5120, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 64},
	)
	if !actualPastStanding["standing"] || !actualPastStanding["history"] {
		t.Fatalf("actual read past standing = %+v, want standing=true history=true", actualPastStanding)
	}
}

func host48WindowModeIDs() []string {
	ids := make([]string, len(host48WindowSpecs))
	for i, w := range host48WindowSpecs {
		ids[i] = w.ID
	}
	return ids
}

// TestPC11ValidateCombined48CellInventoryFromEnv merges all shard*.json
// inventory files in PW_COMBINED_48CELL_INVENTORY_DIR and enforces that all 48
// cells are present with outcome passed_positive (requireAll48Positive=true).
// Returns cleanly when the env var is unset.
func TestPC11ValidateCombined48CellInventoryFromEnv(t *testing.T) {
	invDir := strings.TrimSpace(os.Getenv("PW_COMBINED_48CELL_INVENTORY_DIR"))
	if invDir == "" {
		return
	}

	paths, err := filepath.Glob(filepath.Join(invDir, "shard*.json"))
	testutil.FailErr(t, "glob shard*.json", err)
	sort.Strings(paths)
	if len(paths) == 0 {
		t.Fatalf("no shard*.json files found in %q", invDir)
	}

	merged, err := MergeAndValidateSharded48CellInventories(
		paths, host48Workloads, host48WindowModeIDs(), host48Routes, true,
	)
	testutil.FailErr(t, "MergeAndValidateSharded48CellInventories(requireAll48Positive=true)", err)

	t.Logf("PC11 Combined 48-Cell Inventory verified: shards=%d total_cells=%d passed_positive=%d expected_pre_pc07_refusals=%d failed=%d",
		len(paths), merged.TotalCells, merged.PassedPositive, merged.ExpectedPrePC07Refusals, merged.Failed)

	if outPath := strings.TrimSpace(os.Getenv("PW_COMBINED_48CELL_INVENTORY_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_COMBINED_48CELL_INVENTORY_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		encoded, marshalErr := merged.MarshalJSONSummary()
		testutil.FailErr(t, "MarshalJSONSummary", marshalErr)
		testutil.FailErr(t, "write PW_COMBINED_48CELL_INVENTORY_OUT", os.WriteFile(outPath, []byte(encoded+"\n"), 0o600))
	}
}

// TestPC11ValidateCombined48CellInventoryRejectsIncomplete verifies that
// MergeAndValidateSharded48CellInventories(..., requireAll48Positive=true)
// accepts a complete 48-cell positive inventory and rejects a missing cell or
// non-positive outcome.
func TestPC11ValidateCombined48CellInventoryRejectsIncomplete(t *testing.T) {
	windowModes := host48WindowModeIDs()
	allCells := make([]HostWorkloadCellInventory, 0, 48)
	for _, w := range host48Workloads {
		for _, wm := range windowModes {
			for _, r := range host48Routes {
				allCells = append(allCells, HostWorkloadCellInventory{
					CellID:     fmt.Sprintf("%s/%s/%s", w, wm, r),
					Workload:   w,
					WindowMode: wm,
					Route:      r,
					Outcome:    HostCellOutcomePassedPositive,
				})
			}
		}
	}

	writeShards := func(t *testing.T, cells []HostWorkloadCellInventory) []string {
		t.Helper()
		dir := t.TempDir()
		mid := len(cells) / 2
		parts := [][]HostWorkloadCellInventory{cells[:mid], cells[mid:]}
		paths := make([]string, 0, len(parts))
		for i, part := range parts {
			summary := BuildHost48CellInventorySummary(part)
			encoded, err := summary.MarshalJSONSummary()
			testutil.FailErr(t, "marshal shard", err)
			p := filepath.Join(dir, fmt.Sprintf("shard%d.json", i+1))
			testutil.FailErr(t, "write shard", os.WriteFile(p, []byte(encoded+"\n"), 0o600))
			paths = append(paths, p)
		}
		return paths
	}

	// Positive control: all 48 cells passed_positive across 2 shards.
	completePaths := writeShards(t, allCells)
	merged, err := MergeAndValidateSharded48CellInventories(completePaths, host48Workloads, windowModes, host48Routes, true)
	testutil.FailErr(t, "complete 48-cell positive inventory", err)
	if merged.TotalCells != 48 || merged.PassedPositive != 48 || merged.ExpectedPrePC07Refusals != 0 || merged.Failed != 0 {
		t.Fatalf("unexpected merged counts: %+v", merged)
	}

	t.Run("missing_cell", func(t *testing.T) {
		incomplete := append([]HostWorkloadCellInventory(nil), allCells[:47]...)
		paths := writeShards(t, incomplete)
		if _, err := MergeAndValidateSharded48CellInventories(paths, host48Workloads, windowModes, host48Routes, true); err == nil {
			t.Fatal("expected error when 1 of 48 cells is missing")
		}
	})

	t.Run("non_positive_outcome", func(t *testing.T) {
		nonPositive := append([]HostWorkloadCellInventory(nil), allCells...)
		nonPositive[0].Outcome = HostCellOutcomeExpectedPrePC07Refusal
		paths := writeShards(t, nonPositive)
		if _, err := MergeAndValidateSharded48CellInventories(paths, host48Workloads, windowModes, host48Routes, true); err == nil {
			t.Fatal("expected error when requireAll48Positive=true and a cell has expected_pre_pc07_refusal")
		}
	})
}

// TestPC11DeclaredCompactionTriggerPolicy verifies the independent declared
// compaction trigger boundaries (below/at percentage threshold, at/above hard
// ceiling, at/above row bound), the distinction between background scheduling
// and justified adoption, and rejection of premature or extra history cuts.
func TestPC11DeclaredCompactionTriggerPolicy(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	policy := pc11DeclaredCompactionPolicy{
		budgetTriggerPct:         60,
		targetTokensPct:          35,
		pruneProtectTailMessages: 8,
		keepRecentMessages:       16,
		messageSlice:             80,
		summaryMessageTokens:     512,
		sessionMinSavingsTokens:  256,
		minSavingsPct:            25,
	}
	const (
		liveBudget  = 100000
		hardCeiling = 85000
		maxRows     = 256
	)

	// Strictly below 60% threshold (59,999): neither foreground nor background triggers.
	fg, row, pct, bg := pc11DeclaredCompactionTrigger(59999, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	if fg || row || pct || bg {
		t.Fatalf("below pct threshold: fg=%v row=%v pct=%v bg=%v, want all false", fg, row, pct, bg)
	}
	// Exactly at 60% threshold (60,000) with protected tail only (curRows == 8):
	// pct is true, but background is NOT eligible because curRows <= pruneProtectTailMessages.
	fg, row, pct, bg = pc11DeclaredCompactionTrigger(60000, liveBudget, hardCeiling, 8, 10, maxRows, policy)
	if fg || row || !pct || bg {
		t.Fatalf("at pct with protected tail: fg=%v row=%v pct=%v bg=%v, want pct=true only", fg, row, pct, bg)
	}
	// Exactly at 60% threshold with curRows > 8: background eligible, foreground false.
	fg, row, pct, bg = pc11DeclaredCompactionTrigger(60000, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	if fg || row || !pct || !bg {
		t.Fatalf("at pct with droppable history: fg=%v row=%v pct=%v bg=%v, want pct=true bg=true", fg, row, pct, bg)
	}
	// Exactly at hard ceiling (85,000): foregroundFit false; at 85,001: foregroundFit true.
	fgAt, _, _, _ := pc11DeclaredCompactionTrigger(hardCeiling, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	fgOver, _, _, _ := pc11DeclaredCompactionTrigger(hardCeiling+1, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	if fgAt || !fgOver {
		t.Fatalf("hard ceiling boundary: at=%v over=%v, want false/true", fgAt, fgOver)
	}
	// Row bound: at maxRows (256) false, above maxRows (257) true.
	_, rowAt, _, bgAt := pc11DeclaredCompactionTrigger(10000, liveBudget, hardCeiling, 254, 256, maxRows, policy)
	_, rowOver, _, bgOver := pc11DeclaredCompactionTrigger(10000, liveBudget, hardCeiling, 255, 257, maxRows, policy)
	if rowAt || bgAt || !rowOver || !bgOver {
		t.Fatalf("row bound boundary: at=(%v,%v) over=(%v,%v)", rowAt, bgAt, rowOver, bgOver)
	}

	// Scheduling vs adoption:
	// 1. Protected/recent tail (curRows <= keepRecentMessages) must never be dropped,
	//    even when targetRoom == 0.
	protectedOnly := []pc11HistTurn{{capTokens: 1000, rows: 8}, {capTokens: 1000, rows: 8}}
	if _, adopt := pc11EvaluateBackgroundAdoption(protectedOnly, 2000, 16, 0, false, policy); adopt {
		t.Fatal("expected background adoption refused when only protected/recent rows remain")
	}
	// 2. Prior summary + insufficient newly eligible non-summary tokens (< summary + min_savings)
	//    must NOT justify repeated compaction.
	priorSummaryChurn := []pc11HistTurn{
		{capTokens: 512, rows: 1, isSummary: true},
		{capTokens: 400, rows: 2},
		{capTokens: 1000, rows: 16},
	}
	if _, adopt := pc11EvaluateBackgroundAdoption(priorSummaryChurn, 1912, 19, 0, false, policy); adopt {
		t.Fatal("expected background adoption refused when replacing prior summary with < summary+min_savings new tokens")
	}
	// 3. Row-triggered adoption must strictly reduce rows after adding the 2-row
	//    compaction replacement (user checkpoint bridge + assistant summary).
	noRowRelief := []pc11HistTurn{{capTokens: 200, rows: 2}, {capTokens: 1000, rows: 16}}
	if _, adopt := pc11EvaluateBackgroundAdoption(noRowRelief, 1200, 18, 10000, true, policy); adopt {
		t.Fatal("expected row-triggered adoption refused when simRows+2 == curRows")
	}
	// 4. When newly eligible non-summary tokens meet summary + min_savings above keepRecentMessages,
	//    adoption is justified.
	justifiedTurns := []pc11HistTurn{
		{capTokens: 500, rows: 2},
		{capTokens: 500, rows: 2},
		{capTokens: 1000, rows: 16},
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(justifiedTurns, 2000, 20, 500, false, policy); !adopt || drops != 2 {
		t.Fatalf("expected justified background adoption of 2 turns, got drops=%d adopt=%v", drops, adopt)
	}
	// 5. Initial message_slice=80 page stops at 40 two-row turns when savings floor is met.
	longTurns := make([]pc11HistTurn, 130) // 260 rows (> maxRows 256)
	for i := range longTurns {
		longTurns[i] = pc11HistTurn{capTokens: 200, rows: 2}
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(longTurns, 26000, 260, 50000, true, policy); !adopt || drops != 40 {
		t.Fatalf("expected initial message_slice=80 page to drop 40 two-row turns, got drops=%d adopt=%v", drops, adopt)
	}
	// 6. Prior summary (2 replacement rows) + whole 2-row exchanges boundary:
	//    2 + 39*2 = 80 <= 80, while 2 + 40*2 = 82 > 80 -> drops 40 turns (80 rows).
	summaryPlusExchanges := make([]pc11HistTurn, 0, 130)
	summaryPlusExchanges = append(summaryPlusExchanges, pc11HistTurn{capTokens: 512, rows: pc11CompactionReplacementRows, isSummary: true})
	for i := 0; i < 129; i++ {
		summaryPlusExchanges = append(summaryPlusExchanges, pc11HistTurn{capTokens: 200, rows: 2})
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(summaryPlusExchanges, 512+129*200, pc11CompactionReplacementRows+129*2, 50000, true, policy); !adopt || drops != 40 {
		t.Fatalf("expected prior summary + whole exchanges boundary to drop 40 turns (80 rows), got drops=%d adopt=%v", drops, adopt)
	}
	// 6b. Whole-exchange extension across message_slice=80 (session_reduction.go:127-129):
	//     2 (summary) + 1 (ckptReply) + 38*2 (76) = 79 < 80 -> admits 1 more whole 2-row
	//     exchange to 81 rows (41 turns dropped) rather than splitting an assistant/tool pair.
	oddBoundary := make([]pc11HistTurn, 0, 130)
	oddBoundary = append(oddBoundary, pc11HistTurn{capTokens: 512, rows: pc11CompactionReplacementRows, isSummary: true})
	oddBoundary = append(oddBoundary, pc11HistTurn{capTokens: 200, rows: 1}) // standalone checkpoint reply
	for i := 0; i < 128; i++ {
		oddBoundary = append(oddBoundary, pc11HistTurn{capTokens: 200, rows: 2})
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(oddBoundary, 512+129*200, 3+128*2, 50000, true, policy); !adopt || drops != 41 {
		t.Fatalf("expected 79<80 odd boundary to extend across whole 2-row exchange (41 turns / 81 rows), got drops=%d adopt=%v", drops, adopt)
	}
	// 7. Initial page growth when first 80-row prefix is below absolute+25% savings:
	//    40 two-row turns * 15 tok = 600 < 768 -> page doubles to 160 rows (80 turns = 1200;
	//    1200-512=688 >= max(256, 300)) and adopts for BOTH pct-triggered and row-triggered!
	tinyTurns := make([]pc11HistTurn, 100) // 200 rows, 15 tok/turn
	for i := range tinyTurns {
		tinyTurns[i] = pc11HistTurn{capTokens: 15, rows: 2}
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(tinyTurns, 1500, 200, 100, false, policy); !adopt || drops != 80 {
		t.Fatalf("expected page growth from 80->160 rows when initial prefix < savings floor, got drops=%d adopt=%v", drops, adopt)
	}
	// Even on rowTriggered, first page failing savings floor MUST grow (not bypass savings on page 1).
	if drops, adopt := pc11EvaluateBackgroundAdoption(tinyTurns, 1500, 200, 50000, true, policy); !adopt || drops != 80 {
		t.Fatalf("expected rowTriggered page growth from 80->160 rows when first page fails savings, got drops=%d adopt=%v", drops, adopt)
	}
	// 7b. Row-triggered exhausted page with row relief (simRows+2 < curRows) but
	//     inadequate token savings MUST NOT adopt (session_reduction.go:34-37,64-80).
	tinyExhausted := make([]pc11HistTurn, 40) // 80 rows, 10 tok/turn = 400 < 512 summary
	for i := range tinyExhausted {
		tinyExhausted[i] = pc11HistTurn{capTokens: 10, rows: 2}
	}
	if _, adopt := pc11EvaluateBackgroundAdoption(tinyExhausted, 400, 80, 50000, true, policy); adopt {
		t.Fatal("expected row-triggered exhausted page with inadequate token savings not to adopt")
	}
	// 8. Protected leading human opener (LatestUserRequestID, e.g. direct_claude
	//    messages[0] with root AGENTS.md = 1056 tokens) must NEVER be dropped by
	//    background compaction even when it alone exceeds summary + min_savings.
	protectedOpenerOnly := []pc11HistTurn{
		{capTokens: 1056, rows: 1, isProtectedIntent: true},
		{capTokens: 400, rows: 16},
	}
	if _, adopt := pc11EvaluateBackgroundAdoptionBounded(protectedOpenerOnly, 1, 1456, 17, 0, false, policy); adopt {
		t.Fatal("expected background adoption refused when only the protected leading opener precedes wsStart")
	}

	// Percentage-only failure (40% dominates 256 absolute minimum):
	// 800 input - 512 summary = 288 saved (>= 256 absolute, but < ceil(800*40/100)=320).
	pct40 := policy
	pct40.minSavingsPct = 40
	if pc11MeetsCompactionSavingsFloor(800, pct40) {
		t.Fatal("expected 800 tokens (288 saved) to fail 40% savings floor despite meeting 256 absolute minimum")
	}
	// Estimated 25% lower bound dominates low absolute minimum (64) and lower configured pct (10%):
	// 680 - 512 = 168 saved (>= 64 absolute and >= 10%, but < ceil(680*25/100)=170 -> fails);
	// 684 - 512 = 172 saved (>= ceil(684*25/100)=171 -> passes).
	est25 := policy
	est25.sessionMinSavingsTokens = 64
	est25.minSavingsPct = 10
	if pc11MeetsCompactionSavingsFloor(680, est25) {
		t.Fatal("expected 680 tokens (168 saved) to fail estimated 25% floor despite meeting 64 absolute minimum")
	}
	if !pc11MeetsCompactionSavingsFloor(684, est25) {
		t.Fatal("expected 684 tokens (172 saved) to pass estimated 25% floor")
	}

	// Negative control: premature / extra history cut on warm step 15 where no cut
	// is authorized must be rejected on both direct_claude and automatic_prefix.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	manifest, err := lookupAllowanceManifest(manifests, "review_short", "131k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int { return max(1, len(s)/4) })
	winSpec := host48WindowSpec{ID: "131k_auto", WindowTokens: 131072, WindowSource: compaction.WindowSourceAuto}
	for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
		t.Run("premature_extra_cut_rejected/"+routeKind, func(t *testing.T) {
			modelID := "claude-sonnet-4-6"
			if routeKind == "automatic_prefix" {
				modelID = "gpt-5.4"
			}
			profile := resolvePairedReplayProfile(routeKind, modelID, sched)
			plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest("review_short", winSpec, routeKind, modelID, cfg, manifest, profile, sched, counter)
			testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest", planErr)
			if plan.authorizedCutCount != 0 {
				t.Fatalf("review_short/131k_auto authorizedCutCount = %d, want 0", plan.authorizedCutCount)
			}
			turnFn := pc11PlanCoordTurnTokenLookup(plan)
			clean := makeSyntheticCoordinatorReceipt(t, "review_short", 40, 37, true, winSpec, routeKind, pc11SyntheticStandingTokens, turnFn, pc11SyntheticMutator{})
			prematureCut := makeSyntheticCoordinatorReceipt(t, "review_short", 40, 37, true, winSpec, routeKind, pc11SyntheticStandingTokens, turnFn, pc11SyntheticMutator{
				mutateHistory: func(step int, h []string) []string {
					if step >= 15 && len(h) > 4 {
						// Drop oldest 4 turns prematurely without an authorized cut.
						return append([]string{"[summary] premature cut"}, h[4:]...)
					}
					return h
				},
			})
			cleanRep := evaluatePC11ReferenceCeilingWithPlan(clean, winSpec, routeKind, plan, sched, counter)
			if !cleanRep.Passed {
				t.Fatalf("clean control failed unexpectedly: %+v", cleanRep.Violations)
			}
			cutRep := evaluatePC11ReferenceCeilingWithPlan(prematureCut, winSpec, routeKind, plan, sched, counter)
			assertFixedPC11Allowed(t, cleanRep.Allowed, cutRep.Allowed)
			if cutRep.Passed {
				t.Fatalf("expected premature/extra cut at step 15 to fail gate on %s", routeKind)
			}
			if !hasPC11Violation(cutRep.Violations, "I12", "missing_tier_hit", 15) {
				t.Fatalf("expected I12/missing_tier_hit at step 15 on %s, got %+v", routeKind, cutRep.Violations)
			}
		})
	}
}

// TestPC11WorkingSetAndForegroundFitPolicy verifies the declared active
// working-set allocation/reserve advance (working_set.go, stable_cutoff.go),
// foreground fit +10% calibration margin (request_fit.go), and restart-after-
// compaction cutoff rebuild (authorized ONLY when Boot 1 compacted).
func TestPC11WorkingSetAndForegroundFitPolicy(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	pc11InstallScopedAnchorRegistry(t)
	// 1. Active working-set allocation holds cutoff while within (rows, tokens)
	//    and advances by lessReserve() once exceeded.
	wsRows, wsTokens := pc11ActiveWorkingSetAlloc(24576, 24576, 8601)
	if wsRows != 128 || wsTokens != 16384 {
		t.Fatalf("32k_auto working-set alloc = (%d,%d), want (128,16384)", wsRows, wsTokens)
	}
	turns := make([]pc11HistTurn, 10)
	turns[0] = pc11HistTurn{capTokens: 20, rows: 1}
	for i := 1; i < len(turns); i++ {
		turns[i] = pc11HistTurn{capTokens: 400, rows: 2}
	}
	if got := pc11AdvanceWorkingSetStart(turns, 1, 128, 16384); got != 1 {
		t.Fatalf("working-set within alloc advanced to %d, want held 1", got)
	}
	if got := pc11AdvanceWorkingSetStart(turns, 1, 128, 3000); got <= 1 {
		t.Fatalf("working-set over token alloc stayed at %d, want >1", got)
	}

	// 2. Foreground fit +10% calibration margin, expanded inputLimit, and reboot calibration reset:
	//    (a) Warm turn calibrated boundary:
	//        raw=22341 -> 22341+2235=24576 <= 24576 (no fit);
	//        raw=22342 -> 22342+2235=24577 > 24576 (fit triggered).
	if trig, _ := pc11ForegroundFitTrigger(true, 15000, 7000, 341, 24576, 24576); trig {
		t.Fatal("expected calibrated 24576 == ceiling not to trigger foreground fit")
	}
	if trig, targetRoom := pc11ForegroundFitTrigger(true, 15000, 7000, 342, 24576, 24576); !trig || targetRoom <= 0 {
		t.Fatalf("expected calibrated 24577 > ceiling to trigger foreground fit with positive targetRoom, got trig=%v targetRoom=%d", trig, targetRoom)
	}
	//    (a2) request_fit.go:107 max(EstimateRequestInput, observed*1.1) exact
	//         1-token boundary where raw EstimateRequestInput strictly wins over
	//         observed*1.1 calibration (17943*1.1=19738 <= 20889):
	//         - estInputRaw = 17943 + 51 + 2895 = 20889 <= 20889 -> NO fit,
	//         - estInputRaw = 17943 + 51 + 2896 = 20890 >  20889 -> fit triggered.
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7443, 10325, 175, 20889, 27648, 32768, 1024, 4096,
		17700, 14000, 3690, 51, 2895, 0,
	); trig {
		t.Fatalf("at exact raw floor boundary (estInputRaw=20889 <= 20889, observed*1.1=19738), must not trigger fit")
	}
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7443, 10325, 175, 20889, 27648, 32768, 1024, 4096,
		17700, 14000, 3690, 51, 2896, 0,
	); !trig {
		t.Fatalf("at raw floor boundary+1 (estInputRaw=20890 > 20889, observed*1.1=19738), request_fit.go:107 max must trigger fit")
	}
	//    (a2b) model_metadata.go:200 (Registry.RequestBudget) runs transcript.Project
	//          before EstimateRequestInput, so spliced view.Messages excess (estRawHistDelta < 0)
	//          applies to observed*1.1 (request_fit.go:103) but NOT to raw estInputRaw:
	//          unprojected raw would be 18606 + 2716 = 21322 > 20889, while projected
	//          estInputRaw = 21322 - 663 = 20659 <= 20889 and observed*1.1 = 20467 <= 20889.
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7410, 11021, 175, 20889, 27648, 32768, 1024, 4096,
		17586, 14091, 3629, 51, 2665, -663,
	); trig {
		t.Fatalf("model_metadata.go:200 projected estInputRaw (20659 <= 20889) must not trigger fit despite unprojected 21322 > 20889")
	}
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7410, 11021, 175, 20889, 27648, 32768, 1024, 4096,
		17586, 14091, 3629, 51, 2665, 0,
	); !trig {
		t.Fatalf("without spliced projection delta (estInputRaw=21322 > 20889), raw floor must trigger fit")
	}
	//    (a3) Per-turn EstimateRequestInput tool-call deltas cover all scripted
	//         non-read shapes (request_tools, 3-way task fanout, update_progress,
	//         write command, recall index/record) and return 0 for plain turns.
	if d := pc11ScriptedCoordinatorTurnReqEstTCDelta("restart_mid_session", "32k_auto", 1, 300, 0); d != 0 {
		t.Fatalf("step 1 plain opener must have 0 tool-call delta, got %d", d)
	}
	if d := pc11ScriptedCoordinatorTurnReqEstTCDelta("restart_mid_session", "32k_auto", 151, 300, 0); d != 0 {
		t.Fatalf("restart step 151 plain checkpoint/prompt must have 0 tool-call delta, got %d", d)
	}
	wfReqTools := pc11ScriptedCoordinatorTurnReqEstTCDelta("worker_fanout", "32k_auto", 2, 5, 0)
	wfFanout3 := pc11ScriptedCoordinatorTurnReqEstTCDelta("worker_fanout", "32k_auto", 3, 5, 0)
	wfProg := pc11ScriptedCoordinatorTurnReqEstTCDelta("worker_fanout", "32k_auto", 5, 5, 0)
	implWrite := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 297, 300, 0)
	implProg := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 298, 300, 0)
	implRecIdx := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 299, 300, 0)
	implRecBody := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 300, 300, 0)
	if wfReqTools <= 0 || wfFanout3 <= wfReqTools || wfProg <= 0 || implWrite <= 0 || implProg <= 0 || implRecIdx <= 0 || implRecBody <= 0 {
		t.Fatalf("expected positive per-turn tool-call deltas (fanout3 > single call): reqTools=%d fanout3=%d wfProg=%d write=%d implProg=%d recIdx=%d recBody=%d",
			wfReqTools, wfFanout3, wfProg, implWrite, implProg, implRecIdx, implRecBody)
	}
	//    (b) Expanded inputLimit with MaxTokens <= 0 (request_fit.go:137-142):
	//        frame=19000, history=1200, new=100, hard=20000, residual=30000 ->
	//        raw=20300 > hard(20000), but inputLimit=max(20000, 19000+5000)=24000,
	//        ceiling=min(24000,30000)=24000, calibrated=22330 <= 24000 -> NO rewrite!
	if trig, _ := pc11ForegroundFitTrigger(true, 19000, 1200, 100, 20000, 30000); trig {
		t.Fatal("expected rawInput > hard with calibrated <= expanded ceiling not to authorize a rewrite")
	}
	//    (c) Cold/post-reboot calibration inactive (Boot 1 step 1 / Boot 2 step 151):
	//        raw=22500 <= ceiling(24576) does NOT apply +10% margin -> NO rewrite.
	if trig, _ := pc11ForegroundFitTrigger(false, 15000, 7000, 500, 24576, 24576); trig {
		t.Fatal("expected uncalibrated first call (Boot 1 / Boot 2) with raw <= ceiling not to trigger foreground fit")
	}
	//    (d) Post-fit targetRoom must satisfy calibrated <= ceiling both when
	//        re-evaluating the fitted turn itself AND on the next turn after
	//        accruing the prior exchange into history (histReserve headroom).
	const stepTok = 380
	if trig, targetRoom := pc11ForegroundFitTrigger(true, 15733, 4800, stepTok, 20889, 24576); !trig {
		t.Fatal("expected calibrated overage to trigger foreground fit")
	} else {
		if sameTurnTrig, _ := pc11ForegroundFitTrigger(true, 15733, targetRoom, stepTok, 20889, 24576); sameTurnTrig {
			t.Fatalf("post-fit targetRoom=%d still triggered foreground fit on the same turn", targetRoom)
		}
		if nextTurnTrig, _ := pc11ForegroundFitTrigger(true, 15733, targetRoom+stepTok, stepTok, 20889, 24576); nextTurnTrig {
			t.Fatalf("post-fit targetRoom=%d+%d triggered foreground fit immediately on next turn (insufficient reserve headroom)", targetRoom, stepTok)
		}
	}
	//    (e) Protected-intent preservation in BOTH foreground fit and compaction pages:
	//        - Foreground fit with ONLY protected turns drops 0 (no rewrite authorized).
	//        - Foreground fit with protected opener + non-protected turns preserves opener.
	//        - Interior protected intent (Boot 2 user prompt after unprotected checkpoint)
	//          is skipped and preserved in retained while subsequent unprotected exchanges
	//          remain reducible (matching session_reduction.go:22-23).
	onlyProtected := []pc11HistTurn{
		{capTokens: 2000, rows: 1, isProtectedIntent: true},
		{capTokens: 2000, rows: 1, isProtectedIntent: true},
	}
	if _, _, _, _, _, dropped := pc11DropForegroundFitTurns(onlyProtected, 4000, 4000, 4000, 2, 100, 256, 8); dropped != 0 {
		t.Fatalf("foreground fit dropped %d of protected-only turns, want 0", dropped)
	}
	openerPlusOneTrailing := []pc11HistTurn{
		{capTokens: 1056, rows: 1, isProtectedIntent: true},
		{capTokens: 500, rows: 2},
	}
	keptOne, _, _, _, _, droppedOne := pc11DropForegroundFitTurns(openerPlusOneTrailing, 1556, 1556, 1556, 3, 500, 256, 8)
	if droppedOne != 0 || len(keptOne) != 2 {
		t.Fatalf("foreground fit with protected opener + single trailing exchange must drop 0 even when targetRoom < opener: dropped=%d kept=%+v", droppedOne, keptOne)
	}
	//    (e2) Compaction checkpoint head (isSummary=true) stays preserved during
	//         foreground fit (matching deterministic_fit.go:20,71-84 splitCompactionCheckpointHead)
	//         while still counting toward budget; oldest unprotected body turns drop first.
	summaryPlusBody := []pc11HistTurn{
		{capTokens: 1000, bindingTokens: 1000, rows: pc11CompactionReplacementRows, isSummary: true},
		{capTokens: 400, bindingTokens: 350, rows: 2},
		{capTokens: 400, bindingTokens: 350, rows: 2},
	}
	keptSum, drvSum, _, _, _, droppedSum := pc11DropForegroundFitTurns(summaryPlusBody, 1700, 1800, 1800, 6, 1400, 256, 8)
	if droppedSum != 1 || len(keptSum) != 2 || !keptSum[0].isSummary || drvSum != 1350 {
		t.Fatalf("foreground fit must preserve summary head and drop oldest body turn using bindingTokens: dropped=%d drv=%d kept=%+v", droppedSum, drvSum, keptSum)
	}
	//    (f) Background compaction BudgetTokens (compaction.go:76) scales history-only
	//        workingEst using independent integer arithmetic (ratio floored at 1,
	//        integer truncation for nonintegral ratios) when calibrated, or adds
	//        clamped cold-start reserve on cold start / post-reboot.
	if got := pc11BackgroundBudgetTokens(false, 4000, 0, 0, 24576); got != 4000+24576*25/100 {
		t.Fatalf("cold-start BudgetTokens = %d, want %d", got, 4000+24576*25/100)
	}
	if got := pc11BackgroundBudgetTokens(true, 40000, 60000, 50000, 98304); got != 48000 {
		t.Fatalf("calibrated BudgetTokens = %d, want 48000 (40000 * 60000 / 50000)", got)
	}
	if got := pc11BackgroundBudgetTokens(true, 1000, 1234, 1001, 98304); got != 1232 {
		t.Fatalf("nonintegral ratio BudgetTokens = %d, want 1232 (trunc(1000*1234/1001))", got)
	}
	if got := pc11BackgroundBudgetTokens(true, 40000, 45000, 50000, 98304); got != 40000 {
		t.Fatalf("calibrated BudgetTokens with reported < transcript must floor ratio at 1: got %d, want 40000", got)
	}
	//    (g) Per-turn OpenAI tool-call framing delta: 0 on opener and restart Boot 2
	//        (checkpoint assistant + user prompt have no tool calls), 3x on fanout step 3,
	//        and preserved accurately through pc11VisibleTurns across drops.
	sampleOcc := pc11ScriptedOccurrenceSizes{openaiToolCallDelta: 23}
	if got := pc11ScriptedCoordinatorTurnOAIToolExtra("restart_mid_session", 1, 300, sampleOcc); got != 0 {
		t.Fatalf("opener oaiToolExtra = %d, want 0", got)
	}
	if got := pc11ScriptedCoordinatorTurnOAIToolExtra("restart_mid_session", 151, 300, sampleOcc); got != 0 {
		t.Fatalf("restart Boot 2 (step 151) oaiToolExtra = %d, want 0 (no tool calls)", got)
	}
	if got := pc11ScriptedCoordinatorTurnOAIToolExtra("worker_fanout", 3, 5, sampleOcc); got != 69 {
		t.Fatalf("worker_fanout step 3 oaiToolExtra = %d, want 69 (3*23)", got)
	}
	visWithReboot := []pc11HistTurn{
		{capTokens: 20, oaiToolExtra: 0, rows: 1, isProtectedIntent: true},
		{capTokens: 200, oaiToolExtra: 23, rows: 2},
		{capTokens: 30, oaiToolExtra: 0, rows: 1}, // Boot 1 checkpoint assistant (no tool calls)
		{capTokens: 25, oaiToolExtra: 0, rows: 1, isProtectedIntent: true},
	}
	if _, _, _, _, _, _, _, extra := pc11VisibleTurns(visWithReboot, 2, 0, 0); extra != 0 {
		t.Fatalf("pc11VisibleTurns after dropping tool turn and keeping checkpoint+Boot2 = %d, want 0", extra)
	}
	//    (h) Absolute ordinal-grid anchor vs relative position rounding
	//        (deterministic_fit.go:137-220):
	//        - With non-aligned startOrd=20 (30 turns of 2 rows: ords 20..78), minimum=2
	//          (drop to fit budget) and target=3 (ord=26 -> nearest multiple of 32 is 32,
	//          at turn index 6), whereas position-rounding without ordinals rounds 6 rows
	//          up to 32 rows (index 16).
	//        - When fgReserve > 0 and nearest ordinal anchor falls below target (ord=36 ->
	//          nearest multiple 32 < target), fallback keeps target (never under-dropping).
	ordTurns := make([]pc11HistTurn, 30)
	noOrdTurns := make([]pc11HistTurn, 30)
	for i := range ordTurns {
		ordTurns[i] = pc11HistTurn{capTokens: 100, fitBindingTokens: 100, startOrd: 20 + i*2, rows: 2}
		noOrdTurns[i] = pc11HistTurn{capTokens: 100, fitBindingTokens: 100, startOrd: 0, rows: 2}
	}
	_, _, _, _, _, droppedOrd := pc11DropForegroundFitTurnsWithReserve(ordTurns, 3000, 3000, 3000, 60, 2800, 100, 256, 16)
	_, _, _, _, _, droppedNoOrd := pc11DropForegroundFitTurnsWithReserve(noOrdTurns, 3000, 3000, 3000, 60, 2800, 100, 256, 16)
	if droppedOrd != 6 || droppedNoOrd != 16 {
		t.Fatalf("ordinal grid vs position rounding: got droppedOrd=%d droppedNoOrd=%d, want 6 and 16", droppedOrd, droppedNoOrd)
	}
	// Reserve fallback: target=8 (ord=36 -> nearest multiple 32 is index 6 < target=8),
	// so with fgReserve > 0 it must fall back to target=8 rather than under-dropping to 6.
	_, _, _, _, _, droppedFallback := pc11DropForegroundFitTurnsWithReserve(ordTurns, 3000, 3000, 3000, 60, 2800, 600, 256, 16)
	if droppedFallback != 8 {
		t.Fatalf("ordinal grid reserve fallback: got dropped=%d, want 8 (target)", droppedFallback)
	}
	//    (i) Split-range disjoint omission intervals flanking pinned opener (ord 3)
	//        with leading chrome rows (ord 1-2) (request_fit.go:338-341,457-514).
	splitCanonical := []pc11HistTurn{
		{startOrd: 3, rows: 1, isProtectedIntent: true},
		{startOrd: 4, rows: 2},
		{startOrd: 6, rows: 2},
		{startOrd: 8, rows: 2},
		{startOrd: 10, rows: 2},
		{startOrd: 12, rows: 2},
		{startOrd: 14, rows: 2},
		{startOrd: 16, rows: 2},
	}
	splitIntervals := pc11DisjointOmissionIntervals(2, splitCanonical, 7)
	if len(splitIntervals) != 2 || splitIntervals[0] != [2]int64{1, 2} || splitIntervals[1] != [2]int64{4, 15} {
		t.Fatalf("disjoint omission intervals = %v, want [[1 2] [4 15]]", splitIntervals)
	}
	// Retiring heldFitStart=0 on background adoption clears omission intervals.
	if cleared := pc11DisjointOmissionIntervals(0, splitCanonical, 0); len(cleared) != 0 {
		t.Fatalf("expected 0 omission intervals after adoption reset, got %v", cleared)
	}
	//    (j) Rendered compaction replacement derives from actual dropped scripted turns
	//        and carries prior continuation forward across two successive distinct pages
	//        (continuation_render.go:15-23, session_reduction.go:54-64,143-173).
	contCounter := promptcachesim.NewFixtureCounter("pc11-cont-char4", func(s string) int { return max(1, len(s)/4) })
	page1Turns := []pc11HistTurn{
		{capTokens: 380, bindingTokens: 356, startOrd: 4, readIdx: 1, rows: 2},
		{capTokens: 380, bindingTokens: 356, startOrd: 6, readIdx: 2, rows: 2},
	}
	cont1, smallBind, _, smallWire, contErr := pc11RenderScriptedCompactionReplacement(24576, nil, page1Turns, contCounter)
	testutil.FailErr(t, "render page 1 continuation", contErr)
	if cont1.ThroughOrd != 7 || cont1.RemovedRows != 4 || cont1.Reason != "references_only" || len(cont1.Sources) != 4 {
		t.Fatalf("page 1 continuation metadata mismatch: %+v", cont1)
	}
	page2Turns := make([]pc11HistTurn, 0, 11)
	page2Turns = append(page2Turns, pc11HistTurn{capTokens: smallWire, bindingTokens: smallBind, rows: pc11CompactionReplacementRows, isSummary: true})
	for i := 3; i <= 12; i++ {
		page2Turns = append(page2Turns, pc11HistTurn{capTokens: 380, bindingTokens: 356, startOrd: 4 + (i-1)*2, readIdx: i, rows: 2})
	}
	cont2, largeBind, _, largeWire, contErr := pc11RenderScriptedCompactionReplacement(98304, cont1, page2Turns, contCounter)
	testutil.FailErr(t, "render page 2 continuation", contErr)
	if cont2.ThroughOrd != 27 || cont2.RemovedRows != 24 || len(cont2.Sources) != 24 {
		t.Fatalf("page 2 continuation must merge prior sources and advance ThroughOrd/RemovedRows: %+v", cont2)
	}
	if largeBind <= smallBind || largeWire <= smallWire {
		t.Fatalf("rendered continuation cost must vary with accumulated sources: page1=(%d,%d) page2=(%d,%d)",
			smallBind, smallWire, largeBind, largeWire)
	}
	//    (k) Per-read handles and source coverage grow across digit transitions
	//        (read#9 -> read#10 -> read#100) in canonical and projected forms.
	_, raw9, readErr := pc11ProjectCommandResultBlocksForRead("call_009", "pkg/mod009.go", "package p\nfunc f(){}\n", 9)
	testutil.FailErr(t, "read#9", readErr)
	_, raw100, readErr := pc11ProjectCommandResultBlocksForRead("call_100", "pkg/mod100.go", "package p\nfunc f(){}\n", 100)
	testutil.FailErr(t, "read#100", readErr)
	if !strings.Contains(raw9, "[read#9 pkg/mod009.go:1-2]") || !strings.Contains(raw100, "[read#100 pkg/mod100.go:1-2]") || len(raw100) <= len(raw9) {
		t.Fatalf("per-read handle/coverage transition failed: len9=%d len100=%d", len(raw9), len(raw100))
	}
	//    (l) Per-step module/handle/callID parameters across digit transitions and
	//        restart_mid_session skipping mod150 (host_48cell_matrix_test.go:1524-1544).
	if cid, path, modIdx, readIdx, ok := pc11ScriptedModReadParams("restart_mid_session", 150, 300); !ok || cid != "call_rb_149" || path != "pkg/mod149.go" || modIdx != 149 || readIdx != 149 {
		t.Fatalf("restart step 150 params = (%q,%q,%d,%d,%v), want (call_rb_149,pkg/mod149.go,149,149,true)", cid, path, modIdx, readIdx, ok)
	}
	if _, _, _, _, ok := pc11ScriptedModReadParams("restart_mid_session", 151, 300); ok {
		t.Fatal("restart step 151 (checkpoint + Boot 2) must skip mod150")
	}
	if cid, path, modIdx, readIdx, ok := pc11ScriptedModReadParams("restart_mid_session", 152, 300); !ok || cid != "call_rb_151" || path != "pkg/mod151.go" || modIdx != 151 || readIdx != 150 {
		t.Fatalf("restart step 152 params = (%q,%q,%d,%d,%v), want (call_rb_151,pkg/mod151.go,151,150,true)", cid, path, modIdx, readIdx, ok)
	}
	boot2Cont, _, _, _, boot2ContErr := pc11RenderScriptedCompactionReplacement(
		24576, nil, []pc11HistTurn{{capTokens: 200, bindingTokens: 180, startOrd: 302, modIdx: 151, readIdx: 150, rows: 2}}, contCounter,
	)
	testutil.FailErr(t, "render boot2 continuation", boot2ContErr)
	if len(boot2Cont.Sources) != 2 || boot2Cont.Sources[1].Command != "cat pkg/mod151.go" || len(boot2Cont.Sources[1].Handles) != 2 || boot2Cont.Sources[1].Handles[0] != "read#150" {
		t.Fatalf("restart Boot 2 continuation must carry mod151 command with read#150 handle: %+v", boot2Cont.Sources)
	}
	//    (m) Binding first trim with split omission notices refit (request_fit.go:457-514):
	//        when pass 1 drops 1 turn leaving exactly fgBudget, adding the newly formed
	//        split notices ([1..2] and [4..5], ~140+ tokens) shrinks budget on pass 2 and
	//        forces an additional turn to be dropped; with leadingChromeRows=0 (post-adoption),
	//        [1..2] is never reintroduced.
	refitTurns := []pc11HistTurn{
		{capTokens: 20, fitBindingTokens: 20, startOrd: 3, rows: 1, isProtectedIntent: true},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 4, rows: 2},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 6, rows: 2},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 8, rows: 2},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 10, rows: 2},
	}
	// Without split notices, fgBudget=920 (trim=0, priorOm=0) drops 1 turn (1220 -> 920).
	// With split notices ([1..2] + [4..5] >= 100 tok), pass 2 shrinks budget to <= 820,
	// forcing a 2nd turn to be dropped (1220 -> 620).
	_, _, _, _, _, refitDropped, refitHeld, refitOmBind, _, refitErr := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 0, 2,
		refitTurns, 1220, 1220, 1220, 9,
		920, 0, 0, 0, 0, 256, 2,
		contCounter,
	)
	testutil.FailErr(t, "foreground fit omission refit", refitErr)
	if refitDropped < 2 || refitOmBind <= 0 {
		t.Fatalf("split omission notice refit must force >=2 drops (got dropped=%d held=%d omBind=%d)", refitDropped, refitHeld, refitOmBind)
	}
	// No-progress fit (only protected opener + 1 trailing exchange visible under
	// a nonempty held cutoff) must preserve BOTH priorOmissionBindTok and priorOmissionWireTok.
	noProgVis := []pc11HistTurn{
		{capTokens: 20, fitBindingTokens: 20, startOrd: 3, rows: 1, isProtectedIntent: true},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 10, rows: 2},
	}
	_, _, _, _, _, noProgDrop, noProgHeld, noProgBind, noProgWire, noProgErr := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 4, 2,
		noProgVis, 320, 320, 320, 3,
		100, 0, 0, 148, 152, 256, 2,
		contCounter,
	)
	testutil.FailErr(t, "no-progress fit preserves prior omission notice", noProgErr)
	if noProgDrop != 0 || noProgHeld != 4 || noProgBind != 148 || noProgWire != 152 {
		t.Fatalf("no-progress fit must preserve prior omission costs: drop=%d held=%d bind=%d wire=%d, want 0/4/148/152",
			noProgDrop, noProgHeld, noProgBind, noProgWire)
	}
	// Post-adoption (leadingChromeRows=0) must never reintroduce [1..2].
	postAdoptIvs := pc11DisjointOmissionIntervals(0, refitTurns, refitHeld)
	for _, iv := range postAdoptIvs {
		if iv[0] <= 2 {
			t.Fatalf("post-adoption omission intervals must not reintroduce leading [1..2]: %v", postAdoptIvs)
		}
	}
	openerPlusWork := []pc11HistTurn{
		{capTokens: 1056, rows: 1, isProtectedIntent: true},
		{capTokens: 500, rows: 2},
		{capTokens: 500, rows: 2},
	}
	keptFG, _, _, _, _, droppedFG := pc11DropForegroundFitTurns(openerPlusWork, 2056, 2056, 2056, 5, 1600, 256, 8)
	if droppedFG != 1 || len(keptFG) != 2 || !keptFG[0].isProtectedIntent {
		t.Fatalf("foreground fit must preserve protected opener while dropping oldest non-protected turn: dropped=%d kept=%+v", droppedFG, keptFG)
	}
	interiorProtected := []pc11HistTurn{
		{capTokens: 600, rows: 2},                          // retired Boot 1 turn (dropped)
		{capTokens: 400, rows: 1},                          // Boot 1 checkpoint reply (dropped)
		{capTokens: 400, rows: 1, isProtectedIntent: true}, // Boot 2 user prompt (SKIPPED & preserved!)
		{capTokens: 600, rows: 2},                          // Boot 2 early exchange (dropped)
		{capTokens: 600, rows: 16},                         // Boot 2 recent tail (retained)
	}
	dropsInt, simRowsInt, _, _, _ := pc11SliceBackgroundPage(interiorProtected, 2600, 22, 100, 16, 80, 16)
	if dropsInt != 3 || simRowsInt != 17 {
		t.Fatalf("interior protected Boot 2 prompt must be skipped while allowing subsequent exchanges to reduce: drops=%d simRows=%d, want (3, 17)", dropsInt, simRowsInt)
	}

	// 3. Canonical input-boundary row accounting:
	//    - call 1 receives 1 row (opening user prompt).
	//    - restart_mid_session calls 149, 150 (tool_use+tool_result from 149),
	//      151 (checkpoint reply from 150 + Boot 2 user prompt), and 152 each receive 2 rows.
	//    - worker_fanout call 3 receives 1 assistant + 3 distinct tool results = 4 canonical rows.
	if got := pc11ScriptedStepInputRows("restart_mid_session", 1); got != 1 {
		t.Fatalf("call 1 input rows = %d, want 1", got)
	}
	for _, call := range []int{149, 150, 151, 152} {
		if got := pc11ScriptedStepInputRows("restart_mid_session", call); got != 2 {
			t.Fatalf("restart_mid_session call %d input rows = %d, want 2", call, got)
		}
	}
	if got := pc11ScriptedStepInputRows("worker_fanout", 3); got != 4 {
		t.Fatalf("worker_fanout call 3 canonical input rows = %d, want 4 (1 assistant + 3 tool results)", got)
	}
	if got := pc11ScriptedStepInputRows("worker_fanout", 2); got != 2 {
		t.Fatalf("worker_fanout call 2 canonical input rows = %d, want 2", got)
	}

	// 4. Explicit hard-ceiling reconciliation (live_budget.go:161 + NormalizeConfig 85%
	//    vs allowance_manifest.go MaxInputTokensPerSend) & Boot 2 cutoffRebuilt:
	//    1m_explicit has 0 Boot-1 cuts -> Boot 2 step 151 MUST NOT authorize a cut (I8 warm restart).
	//    131k_explicit compacts in Boot 1 -> Boot 2 step 151 authorizes the single cutoffRebuilt reset.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	compPolicy, err := pc11LoadDeclaredCompactionPolicy(cfg)
	testutil.FailErr(t, "pc11LoadDeclaredCompactionPolicy", err)
	if compPolicy.hardCeilingPct != 85 {
		t.Fatalf("declared hardCeilingPct = %d, want 85", compPolicy.hardCeilingPct)
	}
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	man32k, err := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
	testutil.FailErr(t, "lookup 32k_auto", err)
	coordAllow32k, ok := findProducerAllowance(man32k.SendInventory, modelcall.ProducerCoordinator)
	if !ok {
		t.Fatal("missing coordinator allowance for 32k_auto")
	}
	configuredHard32k := man32k.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
	if configuredHard32k != 24576*85/100 || configuredHard32k >= coordAllow32k.MaxInputTokensPerSend {
		t.Fatalf("32k_auto hard ceiling reconciliation: configured=%d maxForeground=%d", configuredHard32k, coordAllow32k.MaxInputTokensPerSend)
	}
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-ws-fit-char4", func(s string) int { return max(1, len(s)/4) })
	profile := resolvePairedReplayProfile("automatic_prefix", "gpt-5.4", sched)

	man1m, err := lookupAllowanceManifest(manifests, "restart_mid_session", "1m_explicit")
	testutil.FailErr(t, "lookup 1m_explicit", err)
	plan1m, err := buildPC11ScriptedWorkloadPlanFromManifest("restart_mid_session",
		host48WindowSpec{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit},
		"automatic_prefix", "gpt-5.4", cfg, man1m, profile, sched, counter)
	testutil.FailErr(t, "plan restart/1m_explicit", err)
	if plan1m.steps[151].authorizedCut {
		t.Fatal("restart_mid_session/1m_explicit step 151 authorized cut despite 0 Boot-1 cuts")
	}

	man131k, err := lookupAllowanceManifest(manifests, "restart_mid_session", "131k_explicit")
	testutil.FailErr(t, "lookup 131k_explicit", err)
	plan131k, err := buildPC11ScriptedWorkloadPlanFromManifest("restart_mid_session",
		host48WindowSpec{ID: "131k_explicit", WindowTokens: 131072, WindowSource: compaction.WindowSourceExplicit},
		"automatic_prefix", "gpt-5.4", cfg, man131k, profile, sched, counter)
	testutil.FailErr(t, "plan restart/131k_explicit", err)
	if !plan131k.steps[151].authorizedCut {
		t.Fatal("restart_mid_session/131k_explicit step 151 expected cutoffRebuilt reset after Boot-1 compaction")
	}
}

// TestPC11CutStandingPreservationAndPlannerCalibration verifies:
//  1. Fail-closed full aligned standing verification on both routes: any extra
//     leading system block without independent provenance is NOT subtracted,
//     partial standing misses above standingMin are rejected on both routes,
//     and a read ending at wireStandingEnd never satisfies positive history.
//  2. Calibration (+10% margin) is actively exercised through
//     buildPC11ScriptedWorkloadPlanFromManifest with cold-start and Boot 2
//     reboot (step 151) boundaries.
func TestPC11CutStandingPreservationAndPlannerCalibration(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-cut-stand-char4", func(s string) int { return max(1, len(s)/4) })

	// 1. Standing = 15,000 + extra 128-token system block = 15,128 (aligned 15,104).
	//    Fail-closed: absent independent provenance, no subtraction occurs, so
	//    readPrefixEnd=14,976 fails against aligned 15,104 while readPrefixEnd=15,104 passes.
	standingText := strings.Repeat("S", 15000*4)
	extraSysText := strings.Repeat("E", 128*4)
	userText := strings.Repeat("U", 256*4)

	autoProfile := resolvePairedReplayProfile("automatic_prefix", "gpt-5.4", sched)
	autoBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "system", "content": extraSysText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal auto body", err)
	autoParsed, err := promptcachesim.ParseOpenAIRequest(autoBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse auto body", err)
	autoBounds := pc11ReferenceTierBounds{minStandingNeed: 7680, minHistoryNeed: 128}

	// (a) Fail-closed: extra 128-token system block is NOT subtracted, so 14,976 fails
	//     against aligned 15,104; full aligned read 15,104 passes standing.
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, autoParsed, autoProfile, autoBounds)["standing"] {
		t.Fatal("automatic_prefix: extra system block without provenance must fail closed (14976 < 15104)")
	}
	if !extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 15104}}, autoParsed, autoProfile, autoBounds)["standing"] {
		t.Fatal("automatic_prefix: expected full aligned standing hit (15104) to pass")
	}
	// (a2) Standing sequence structure + identity + exact additional history notice:
	//      Authorize excluding ONLY the single additional notice when the full
	//      prior standing sequence remains intact before it; keep wireStandingEnd
	//      for history coverage.
	baselineAutoBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal baseline auto body", err)
	baselineAutoParsed, err := promptcachesim.ParseOpenAIRequest(baselineAutoBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse baseline auto body", err)
	authStandingHashes := pc11LeadingSystemHashes(baselineAutoParsed)

	autoBoundsExactNotice := pc11ReferenceTierBounds{
		minStandingNeed:                7680,
		minHistoryNeed:                 128,
		expectedLeadingOmissionNotice:  extraSysText,
		authorizedStandingSystemHashes: authStandingHashes,
	}
	exactHits := extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, autoParsed, autoProfile, autoBoundsExactNotice)
	if !exactHits["standing"] || exactHits["history"] {
		t.Fatalf("automatic_prefix exact-match leading omission notice hits = %+v, want standing=true history=false", exactHits)
	}
	// Negative control 1 (wrong text): extra leading system block with non-matching text fails closed.
	autoBoundsWrongNotice := pc11ReferenceTierBounds{
		minStandingNeed:                7680,
		minHistoryNeed:                 128,
		expectedLeadingOmissionNotice:  "different notice text",
		authorizedStandingSystemHashes: authStandingHashes,
	}
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, autoParsed, autoProfile, autoBoundsWrongNotice)["standing"] {
		t.Fatal("automatic_prefix: wrong-text extra system block must fail closed")
	}
	// Negative control 2 (notice collision): in a 2-block standing sequence
	// [standingText (15,000), lastStandingBlock (128)], replacing the last genuine
	// standing block with the exact expected notice and omitting the extra history
	// row leaves total=15,128 (aligned 15,104); read=14,976 MUST fail closed.
	lastStandingBlock := strings.Repeat("G", 128*4)
	twoBlockBaselineBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "system", "content": lastStandingBlock},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal 2-block baseline body", err)
	twoBlockBaselineParsed, err := promptcachesim.ParseOpenAIRequest(twoBlockBaselineBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse 2-block baseline body", err)
	twoBlockHashes := pc11LeadingSystemHashes(twoBlockBaselineParsed)
	collisionBounds := pc11ReferenceTierBounds{
		minStandingNeed:                7680,
		minHistoryNeed:                 128,
		expectedLeadingOmissionNotice:  extraSysText,
		authorizedStandingSystemHashes: twoBlockHashes,
	}
	collisionBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "system", "content": extraSysText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal collision body", err)
	collisionParsed, err := promptcachesim.ParseOpenAIRequest(collisionBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse collision body", err)
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, collisionParsed, autoProfile, collisionBounds)["standing"] {
		t.Fatal("automatic_prefix: notice-collision replacing last genuine standing block must fail closed")
	}
	// Negative control 3 (changed standing): mutating the genuine standing block even
	// when the exact expected additional history notice is present MUST fail closed.
	changedStandingBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": strings.Repeat("M", 15000*4)},
			{"role": "system", "content": extraSysText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal changed standing body", err)
	changedStandingParsed, err := promptcachesim.ParseOpenAIRequest(changedStandingBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse changed standing body", err)
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, changedStandingParsed, autoProfile, autoBoundsExactNotice)["standing"] {
		t.Fatal("automatic_prefix: genuinely changed standing block with valid notice must fail closed")
	}
	// (a3) attempt_control.go attemptResumeRows (32) suppression boundary:
	if pc11AttemptAdmitted(100, 116) || pc11AttemptAdmitted(100, 131) {
		t.Fatal("background compaction must remain suppressed while appended rows < 32")
	}
	if !pc11AttemptAdmitted(100, 132) || !pc11AttemptAdmitted(0, 10) {
		t.Fatal("background compaction must unlock at >= 32 appended rows or after generation/intent reset")
	}
	// (b) Read ending at wireStandingEnd (15,128) MUST NOT satisfy positive history requirement.
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 15128}}, autoParsed, autoProfile, autoBounds)["history"] {
		t.Fatal("automatic_prefix: read ending at wireStandingEnd (15128) must NOT satisfy positive history requirement")
	}
	// (c) Partial standing miss above standingMin (10,240 >= 7,680, < 15,104) MUST FAIL.
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 10240}}, autoParsed, autoProfile, autoBounds)["standing"] {
		t.Fatal("automatic_prefix: partial standing miss (10240 < 15104) above standingMin (7680) must be rejected")
	}

	// (d) direct_claude: full standing hit passes; partial standing miss above standingMin fails.
	directProfile := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", sched)
	directBody, err := json.Marshal(map[string]any{
		"model":  "claude-sonnet-4-6",
		"system": []map[string]any{{"type": "text", "text": standingText, "cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}}},
		"messages": []map[string]any{
			{"role": "user", "content": []map[string]any{{"type": "text", "text": userText}}},
		},
	})
	testutil.FailErr(t, "marshal direct body", err)
	directParsed, err := promptcachesim.ParseAnthropicRequest(directBody, directProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse direct body", err)
	directBounds := pc11ReferenceTierBounds{minStandingNeed: 7680, minHistoryNeed: 0}
	if !extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 15000}}, directParsed, directProfile, directBounds)["standing"] {
		t.Fatal("direct_claude: expected full standing hit (15000) to pass")
	}
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 10240}}, directParsed, directProfile, directBounds)["standing"] {
		t.Fatal("direct_claude: partial standing miss (10240 < 15000) above standingMin (7680) must be rejected")
	}

	// 2. Exercise calibration choice through buildPC11ScriptedWorkloadPlanFromManifest:
	//    (a) implementation_long/32k_auto calibrated warm turns trigger strictly
	//        before uncalibrated raw-input fit, while Boot 1 step 1 has no cut.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	man32k, err := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
	testutil.FailErr(t, "lookup implementation_long/32k_auto", err)
	win32k := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
	plan, err := buildPC11ScriptedWorkloadPlanFromManifest("implementation_long", win32k, "automatic_prefix", "gpt-5.4", cfg, man32k, autoProfile, sched, counter)
	testutil.FailErr(t, "plan implementation_long/32k_auto", err)
	if plan.steps[1].authorizedCut {
		t.Fatal("Boot 1 step 1 must not authorize a cut on cold start")
	}
	compPolicy, err := pc11LoadDeclaredCompactionPolicy(cfg)
	testutil.FailErr(t, "pc11LoadDeclaredCompactionPolicy", err)
	hardCeiling := min(man32k.Window.EffectiveLiveBudgetTokens*compPolicy.hardCeilingPct/100, plan.inputs.MaxForegroundInputTokens)
	fitFrame := plan.inputs.ScriptedStandingDriverTokens + plan.inputs.ScriptedVolatileTailTokens
	accHist := 0
	uncalibratedFirst := 0
	for _, ps := range plan.steps {
		if ps.producer != modelcall.ProducerCoordinator {
			continue
		}
		stepBind := ps.newHistoryFitBindingTokens
		if stepBind <= 0 {
			stepBind = ps.newHistoryCapTokens
		}
		if trig, _ := pc11ForegroundFitTrigger(false, fitFrame, accHist, stepBind, hardCeiling, plan.inputs.PhysicalResidualTokens); trig {
			uncalibratedFirst = ps.occurrenceIndex
			break
		}
		accHist += stepBind
	}
	if plan.firstAuthorizedCutStep <= 2 || (uncalibratedFirst > 0 && plan.firstAuthorizedCutStep >= uncalibratedFirst) {
		t.Fatalf("expected calibrated planner first cut (%d) strictly before uncalibrated raw-input fit (%d)",
			plan.firstAuthorizedCutStep, uncalibratedFirst)
	}
	//    (b) restart_mid_session Boot 2 step 151 reboot calibration boundary through
	//        the planner: on 1m_auto (0 Boot-1 cuts, uncalibrated Boot 2 step 151),
	//        step 151 MUST NOT authorize a cut.
	manRestart1mAuto, err := lookupAllowanceManifest(manifests, "restart_mid_session", "1m_auto")
	testutil.FailErr(t, "lookup restart_mid_session/1m_auto", err)
	win1mAuto := host48WindowSpec{ID: "1m_auto", WindowTokens: 1048576, WindowSource: compaction.WindowSourceAuto}
	planRestart, err := buildPC11ScriptedWorkloadPlanFromManifest("restart_mid_session", win1mAuto, "automatic_prefix", "gpt-5.4", cfg, manRestart1mAuto, autoProfile, sched, counter)
	testutil.FailErr(t, "plan restart_mid_session/1m_auto", err)
	if planRestart.steps[151].authorizedCut {
		t.Fatal("restart_mid_session/1m_auto Boot 2 step 151 must not authorize a cut (0 Boot-1 cuts, post-reboot uncalibrated)")
	}
}

// TestPC11RecallIndexScriptedMatches verifies that recall index construction
// gates both opener and Boot 2 user prompts on scripted query matches, enforces
// exact fixture role ordering and monotonic Ord/Seq coordinates, omits
// nonmatching openers (preventing phantom write allowance), and selects the
// tool record for step-2 record lookup.
func TestPC11RecallIndexScriptedMatches(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	counter := promptcachesim.NewFixtureCounter("pc11-recall-match-char4", func(s string) int { return max(1, len(s)/4) })
	const (
		userID = "00000000-0000-4000-8000-000000000201"
		toolID = "00000000-0000-4000-8000-000000000202"
		asstID = "00000000-0000-4000-8000-000000000203"
	)
	handles := []string{"read#1", "command#1"}

	// restart_mid_session: opener does NOT contain H48RestartAnchor001; Boot 2 user
	// prompt DOES. Exact 3 entries must be [tool, user, assistant] with monotonic Ord/Seq.
	restartOpener := host48FirstPrompt("restart_mid_session")
	if strings.Contains(restartOpener, "H48RestartAnchor001") {
		t.Fatalf("expected restart_mid_session opener not to contain H48RestartAnchor001: %q", restartOpener)
	}
	_, restartRaw, err := pc11ProjectCommandResultBlocks("call_h48_001", "package h48rb\nfunc H48RestartAnchor001() string { return \"rb-001\" }\n")
	testutil.FailErr(t, "project restart mod001", err)
	restartIdxTok, _, restartIdxRes, err := pc11MeasureRecallIndexTurn(
		"restart_mid_session", "H48RestartAnchor001", restartOpener, restartRaw, userID, toolID, asstID, handles, 1800, counter,
	)
	testutil.FailErr(t, "pc11MeasureRecallIndexTurn restart_mid_session", err)
	if restartIdxRes.History == nil || len(restartIdxRes.History.Entries) != 3 {
		t.Fatalf("restart_mid_session recall index entries = %+v, want 3", restartIdxRes.History)
	}
	wantRestartRoles := []string{"tool", "user", "assistant"}
	for i, wantRole := range wantRestartRoles {
		if got := restartIdxRes.History.Entries[i].Role; got != wantRole {
			t.Fatalf("restart_mid_session entry %d role = %q, want %q", i, got, wantRole)
		}
	}
	if restartIdxRes.History.Entries[0].MessageID != toolID {
		t.Fatalf("restart_mid_session first match MessageID = %q, want tool %q", restartIdxRes.History.Entries[0].MessageID, toolID)
	}
	// Step 2 record lookup must still select the tool entry and pass structural verification.
	_, _, err = pc11MeasureRecallRecordTurn(restartIdxRes, restartRaw, 1800, counter)
	testutil.FailErr(t, "pc11MeasureRecallRecordTurn restart_mid_session", err)

	// review_short: opener DOES contain H48Anchor001 -> exact [user, tool, assistant].
	reviewOpener := host48FirstPrompt("review_short")
	_, reviewRaw, err := pc11ProjectCommandResultBlocks("call_h48_001", "package h48pkg\nfunc H48Anchor001() string { return \"v-001\" }\n")
	testutil.FailErr(t, "project review mod001", err)
	_, _, reviewIdxRes, err := pc11MeasureRecallIndexTurn(
		"review_short", "H48Anchor001", reviewOpener, reviewRaw, userID, toolID, asstID, handles, 1800, counter,
	)
	testutil.FailErr(t, "pc11MeasureRecallIndexTurn review_short", err)
	wantReviewRoles := []string{"user", "tool", "assistant"}
	for i, wantRole := range wantReviewRoles {
		if got := reviewIdxRes.History.Entries[i].Role; got != wantRole {
			t.Fatalf("review_short entry %d role = %q, want %q", i, got, wantRole)
		}
	}

	// Nonmatching opener on review_short must fail fixture verification (never silently
	// drop a required match or grant phantom write allowance).
	if _, _, _, err := pc11MeasureRecallIndexTurn(
		"review_short", "H48Anchor001", "unrelated opener without anchor", reviewRaw, userID, toolID, asstID, handles, 1800, counter,
	); err == nil {
		t.Fatal("expected error when review_short opener omits anchorQuery")
	}
	// Extra phantom opener match on restart_mid_session must also fail fixture verification.
	if tok, _, _, err := pc11MeasureRecallIndexTurn(
		"restart_mid_session", "H48RestartAnchor001", "phantom opener H48RestartAnchor001", restartRaw, userID, toolID, asstID, handles, 1800, counter,
	); err == nil {
		t.Fatalf("expected error when restart_mid_session opener grants phantom 4th entry (tok=%d vs %d)", tok, restartIdxTok)
	}
}

func TestPC11CommandProjectionAndReceiptEligibility(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	catalog, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	counter := promptcachesim.NewFixtureCounter("pc11-cmd-proj", func(s string) int {
		return max(1, len(s)/4)
	})

	// 1. Ask vs Build command schema projection (toolexecution.ProjectCommandMeta
	//    + PruneCommandParkSchema): Build includes mutation/external_exec/network
	//    description_effects and progress_update, so Build > Ask strictly.
	askWire, askFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"command"}, true)
	testutil.FailErr(t, "project ask command", err)
	buildWire, buildFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"command", "update_progress"}, false)
	testutil.FailErr(t, "project build command", err)
	// Compare command alone in build mode by subtracting update_progress.
	progWire, progFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"update_progress"}, false)
	testutil.FailErr(t, "project update_progress", err)
	buildCmdWire, buildCmdFit := buildWire-progWire, buildFit-progFit
	if buildCmdWire <= askWire || buildCmdFit <= askFit {
		t.Fatalf("expected build command projection (%d/%d) > ask (%d/%d)", buildCmdWire, buildCmdFit, askWire, askFit)
	}
	// 1b. Tool-identity verification: bundled skills are
	//     discovered so skills_read stays offered on observe_investigate and
	//     implement_investigate, while implement_park omits it by surface floor.
	askList, buildList, parkList, _, err := pc11LoadActiveToolLists()
	testutil.FailErr(t, "pc11LoadActiveToolLists", err)
	if !slices.Contains(askList, "skills_read") || !slices.Contains(buildList, "skills_read") {
		t.Fatalf("expected skills_read in observe_investigate and implement_investigate floors")
	}
	if slices.Contains(parkList, "skills_read") {
		t.Fatalf("expected implement_park floor to omit skills_read")
	}
	skillsWire, skillsFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"skills_read"}, false)
	testutil.FailErr(t, "project skills_read", err)
	if skillsWire <= 0 || skillsFit <= 0 {
		t.Fatalf("expected skills_read to be counted (not hidden), got wire=%d fit=%d", skillsWire, skillsFit)
	}
	// Verify tools.ProjectProviderToolMeta compacts update_progress.objective.
	progMeta, ok := catalog.ToolMeta("update_progress")
	if !ok {
		t.Fatal("bundled catalog missing update_progress")
	}
	rawProgArgs, err := json.Marshal(toolschema.ProjectToolArgsSchema("update_progress", progMeta.ArgsSchema, toolschema.ProjectOptions{}))
	testutil.FailErr(t, "marshal raw update_progress args", err)
	if progFit >= tokenest.EstimateDefault(progMeta.Name)+tokenest.EstimateDefault(progMeta.Description)+16+tokenest.EstimateDefault(string(rawProgArgs)) {
		t.Fatalf("expected ProjectProviderToolMeta to compact update_progress.objective, got progFit=%d", progFit)
	}

	// 1c. Bundled stock skills & implement-spawn projection:
	//     ResolveStockCatalog isolates bundled skills from local device extension
	//     state, filters per-surface via SkillToolsOfferedForReader, and returns
	//     a deterministic sorted list; RenderImplementSpawnInject renders the real
	//     spawn guidance when task is offered.
	askPlan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "observe_investigate", SessionMode: api.SessionModeAsk}, 1)
	testutil.FailErr(t, "CompileToolPlan observe_investigate Ask", err)
	if askPlan.Addressable("update_progress") || askPlan.Addressable("ask_user") {
		t.Fatalf("observe_investigate in Ask mode without active workflow must omit update_progress and ask_user")
	}
	// Verify shared pc11ProjectToolMetas prunes read-only command fields in Ask mode
	// (fail-closed if command/properties is absent) and applies profile-specific
	// watch projection (coordinator retains standing; explore_readonly worker
	// restricts delivery to ["collect"] and removes standing).
	toolProfiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	askMetas, askProjected, err := pc11ProjectToolMetas(catalog, toolProfiles, prompts.CoordinatorProfileID, askList, true)
	testutil.FailErr(t, "pc11ProjectToolMetas ask", err)
	if _, hasProg := askProjected[progress.AuthoringToolID]; hasProg {
		t.Fatalf("Ask-projected schemas without active workflow must omit %q", progress.AuthoringToolID)
	}
	if _, hasAskUser := askProjected["ask_user"]; hasAskUser {
		t.Fatalf("Ask-projected schemas without active workflow must omit ask_user")
	}
	gotAskNames := make([]string, 0, len(askMetas))
	for _, m := range askMetas {
		gotAskNames = append(gotAskNames, m.Name)
	}
	wantAskNames := slices.Clone(askPlan.ImmediateNames())
	sort.Strings(gotAskNames)
	sort.Strings(wantAskNames)
	if !slices.Equal(gotAskNames, wantAskNames) {
		t.Fatalf("Ask-projected observe_investigate tool names = %v, want compiled plan %v", gotAskNames, wantAskNames)
	}
	cmdSchema, hasCmd := askProjected["command"]
	if !hasCmd {
		t.Fatalf("Ask-projected schemas missing command")
	}
	cmdProps, ok := cmdSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("Ask-projected command schema missing properties map: %#v", cmdSchema)
	}
	for _, pruned := range toolschema.CommandReadOnlyPrunedFields() {
		if _, stillPresent := cmdProps[pruned]; stillPresent {
			t.Fatalf("Ask-projected command schema must prune %q", pruned)
		}
	}
	coordWatch, hasCoordWatch := askProjected["watch"]
	if !hasCoordWatch {
		t.Fatalf("Ask-projected coordinator schemas must retain watch")
	}
	coordWatchProps, ok := coordWatch["properties"].(map[string]any)
	if !ok {
		t.Fatalf("coordinator watch schema missing properties map")
	}
	if _, hasStanding := coordWatchProps["standing"]; !hasStanding {
		t.Fatalf("coordinator watch schema should retain standing property")
	}
	// Schema-isolation control: projecting a non-coordinator profile before the
	// coordinator profile must never mutate the shared stock catalog or affect
	// subsequent coordinator projections (watch and watch_control).
	stockWatchCtrlBefore, ok := catalog.ToolMeta("watch_control")
	if !ok {
		t.Fatalf("bundled catalog missing watch_control")
	}
	stockWatchCtrlBeforeJSON, err := json.Marshal(stockWatchCtrlBefore.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch_control before", err)
	stockWatchBefore, ok := catalog.ToolMeta("watch")
	if !ok {
		t.Fatalf("bundled catalog missing watch")
	}
	stockWatchBeforeJSON, err := json.Marshal(stockWatchBefore.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch before", err)
	_, workerProjected, err := pc11ProjectToolMetas(catalog, toolProfiles, "explore_readonly", []string{"command", "watch", "watch_control"}, false)
	testutil.FailErr(t, "pc11ProjectToolMetas explore_readonly command+watch+watch_control", err)
	workerCmdProps, ok := workerProjected["command"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("explore_readonly command schema missing properties map")
	}
	for _, pruned := range toolschema.CommandReadOnlyPrunedFields() {
		if _, stillPresent := workerCmdProps[pruned]; stillPresent {
			t.Fatalf("explore_readonly command schema must prune %q (profile command_effects=[read_only])", pruned)
		}
	}
	workerWatchProps, ok := workerProjected["watch"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch schema missing properties map")
	}
	if _, hasStanding := workerWatchProps["standing"]; hasStanding {
		t.Fatalf("non-coordinator watch schema must omit standing property")
	}
	deliveryProp, ok := workerWatchProps["delivery"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch schema missing delivery property")
	}
	deliveryEnum, ok := deliveryProp["enum"].([]any)
	if !ok || len(deliveryEnum) != 1 || deliveryEnum[0] != "collect" {
		t.Fatalf("non-coordinator watch delivery enum = %#v, want [collect]", deliveryProp["enum"])
	}
	workerWatchCtrlProps, ok := workerProjected["watch_control"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch_control schema missing properties map")
	}
	wcDelivery, ok := workerWatchCtrlProps["delivery"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch_control schema missing delivery property")
	}
	wcDeliveryEnum, ok := wcDelivery["enum"].([]any)
	if !ok || len(wcDeliveryEnum) != 1 || wcDeliveryEnum[0] != "collect" {
		t.Fatalf("non-coordinator watch_control delivery enum = %#v, want [collect]", wcDelivery["enum"])
	}
	// Verify stock catalog and subsequent coordinator watch_control projection were not mutated.
	stockWatchCtrlAfter, _ := catalog.ToolMeta("watch_control")
	stockWatchCtrlAfterJSON, err := json.Marshal(stockWatchCtrlAfter.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch_control after", err)
	if string(stockWatchCtrlAfterJSON) != string(stockWatchCtrlBeforeJSON) {
		t.Fatalf("projecting explore_readonly mutated stock watch_control schema")
	}
	stockWatchAfter, _ := catalog.ToolMeta("watch")
	stockWatchAfterJSON, err := json.Marshal(stockWatchAfter.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch after", err)
	if string(stockWatchAfterJSON) != string(stockWatchBeforeJSON) {
		t.Fatalf("projecting explore_readonly mutated stock watch schema")
	}
	_, coordAfterWorker, err := pc11ProjectToolMetas(catalog, toolProfiles, prompts.CoordinatorProfileID, []string{"watch", "watch_control"}, false)
	testutil.FailErr(t, "pc11ProjectToolMetas coordinator after worker", err)
	if coordWCProps, ok := coordAfterWorker["watch_control"]["properties"].(map[string]any); ok {
		if dProp, ok := coordWCProps["delivery"].(map[string]any); ok {
			if enumVals, ok := dProp["enum"].([]any); ok && len(enumVals) <= 1 {
				t.Fatalf("coordinator watch_control delivery enum unexpectedly narrowed to %#v after worker projection", enumVals)
			}
		}
	}
	if _, _, err := pc11ProjectToolMetas(catalog, toolProfiles, "nonexistent_pc11_profile", []string{"command"}, false); err == nil {
		t.Fatalf("pc11ProjectToolMetas must fail closed on unknown profile ID")
	}
	// Ask-mode ConstrainSessionProfiles control: observe_investigate must define
	// and constrain profile_command_mutation/external_exec to false while
	// implement_investigate retains them as true.
	askRdr, err := pc11CompileSurfaceToolPlan("observe_investigate")
	testutil.FailErr(t, "pc11CompileSurfaceToolPlan observe_investigate", err)
	buildRdr, err := pc11CompileSurfaceToolPlan("implement_investigate")
	testutil.FailErr(t, "pc11CompileSurfaceToolPlan implement_investigate", err)
	askVars, err := prompts.Vars(askRdr, nil)
	testutil.FailErr(t, "prompts.Vars observe_investigate", err)
	buildVars, err := prompts.Vars(buildRdr, nil)
	testutil.FailErr(t, "prompts.Vars implement_investigate", err)
	requireBoolVar := func(vars map[string]any, label, key string, want bool) {
		raw, exists := vars[key]
		if !exists {
			t.Fatalf("%s missing required reader fact %q", label, key)
		}
		got, ok := raw.(bool)
		if !ok {
			t.Fatalf("%s reader fact %q has non-bool type %T (%v)", label, key, raw, raw)
		}
		if got != want {
			t.Fatalf("%s reader fact %q = %v, want %v", label, key, got, want)
		}
	}
	requireBoolVar(askVars, "observe_investigate", "profile_command_mutation", false)
	requireBoolVar(askVars, "observe_investigate", "profile_command_external_exec", false)
	requireBoolVar(buildVars, "implement_investigate", "profile_command_mutation", true)
	requireBoolVar(buildVars, "implement_investigate", "profile_command_external_exec", true)
	// ProfileCanPark control (executor_tool_metadata.go:160-166, toolschema/projection.go:337-342):
	// PruneCommandParkSchema deletes until_complete. Both coordinator (where wait
	// is deferred on implement_investigate) and explore_readonly declare wait: sticky
	// and process_done, so both retain until_complete; a profile lacking process_done
	// or wait visibility prunes until_complete.
	_, buildCoordProj, err := pc11ProjectToolMetas(catalog, toolProfiles, prompts.CoordinatorProfileID, buildList, false)
	testutil.FailErr(t, "pc11ProjectToolMetas coordinator build", err)
	buildCmdProps, ok := buildCoordProj["command"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("coordinator build command schema missing properties map")
	}
	if _, hasUntilComplete := buildCmdProps["until_complete"]; !hasUntilComplete {
		t.Fatalf("coordinator build command schema must retain until_complete (wait + process_done visible in coordinator profile)")
	}
	if _, hasUntilComplete := workerCmdProps["until_complete"]; !hasUntilComplete {
		t.Fatalf("explore_readonly command schema must retain until_complete (wait + process_done visible in explore_readonly profile)")
	}
	noParkProfiles := slices.Clone(toolProfiles)
	for i := range noParkProfiles {
		if noParkProfiles[i].ID == "explore_readonly" {
			noParkProfiles[i].WaitConditions = nil
		}
	}
	_, noParkProj, err := pc11ProjectToolMetas(catalog, noParkProfiles, "explore_readonly", []string{"command"}, false)
	testutil.FailErr(t, "pc11ProjectToolMetas no-park profile", err)
	noParkCmdProps, ok := noParkProj["command"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("no-park command schema missing properties map")
	}
	if _, hasUntilComplete := noParkCmdProps["until_complete"]; hasUntilComplete {
		t.Fatalf("profile without process_done wait_conditions must prune until_complete")
	}
	// RunStateRunning overlay control (surface/profile.go:73-75,262-265):
	// binding the running workflow overlay increases standing prompt tokens.
	implNoOverlay, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md"},
	)
	testutil.FailErr(t, "pc11RenderCoordinatorStandingPrompt without running overlay", err)
	implWithOverlay, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md", "agents/coordinator-mode-running.md"},
	)
	testutil.FailErr(t, "pc11RenderCoordinatorStandingPrompt with running overlay", err)
	if implWithOverlay <= implNoOverlay {
		t.Fatalf("expected RunStateRunning overlay to add standing prompt tokens: with=%d without=%d", implWithOverlay, implNoOverlay)
	}
	// Ambient host-resources + inventory-sensitivity + PATH-invariance control
	// (machine.go:117-123, ambient.go:149-164): Build (mutationCapable=true)
	// projects ambient host resources and changes when inventory changes, while
	// Ask (mutationCapable=false) omits them for PromptOmit+AccessAllow states.
	buildHostRes, err := pc11ProjectAmbientHostResources(buildRdr, true)
	testutil.FailErr(t, "pc11ProjectAmbientHostResources build", err)
	buildHostResSmall, err := pc11ProjectAmbientHostResourcesForInventory(buildRdr, true, []string{"go"})
	testutil.FailErr(t, "pc11ProjectAmbientHostResourcesForInventory go-only", err)
	askHostRes, err := pc11ProjectAmbientHostResources(askRdr, false)
	testutil.FailErr(t, "pc11ProjectAmbientHostResources ask", err)
	if len(buildHostRes.HostResources) == 0 {
		t.Fatalf("expected non-empty ambient host resources for Build (mutationCapable=true)")
	}
	if len(buildHostResSmall.HostResources) >= len(buildHostRes.HostResources) {
		t.Fatalf("expected smaller host-resource inventory to project fewer ambient rows: small=%d full=%d",
			len(buildHostResSmall.HostResources), len(buildHostRes.HostResources))
	}
	if len(askHostRes.HostResources) != 0 {
		t.Fatalf("expected empty ambient host resources for Ask (mutationCapable=false), got %d", len(askHostRes.HostResources))
	}
	// hostresources/discovery.go:102: realizations with empty Platforms apply on
	// every platform, so gh-cli retains its declared capability uses.
	ghHostRes, err := pc11ProjectAmbientHostResourcesForInventory(buildRdr, true, []string{"gh-cli"})
	testutil.FailErr(t, "pc11ProjectAmbientHostResourcesForInventory gh-cli", err)
	if len(ghHostRes.HostResources) != 1 || len(ghHostRes.HostResources[0].Uses) == 0 {
		t.Fatalf("expected gh-cli platform-agnostic realization to project uses, got %+v", ghHostRes.HostResources)
	}
	if usesVar := prompts.AgentPromptSurfaceTemplateVars(ghHostRes)["agent_host_resource_uses"]; usesVar == nil {
		t.Fatal("expected non-nil agent_host_resource_uses for gh-cli")
	}
	askPromptDiag, err := pc11RenderCoordinatorStandingPrompt(
		counter, "observe_investigate", "agents/coordinator-surface-ask.md",
		[]string{"agents/coordinator-mode-observe-investigate.md"},
	)
	testutil.FailErr(t, "pc11RenderCoordinatorStandingPrompt observe_investigate", err)
	askToolDiag, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, askList, true)
	testutil.FailErr(t, "pc11CountProjectedToolSchemas ask", err)
	buildToolDiag, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, buildList, false)
	testutil.FailErr(t, "pc11CountProjectedToolSchemas build", err)
	t.Logf("PC11 standing breakdown (counter=%s): observe_investigate prompt=%d tools=%d total=%d | implement_investigate prompt=%d tools=%d total=%d",
		counter.Identity, askPromptDiag, askToolDiag, askPromptDiag+askToolDiag, implWithOverlay, buildToolDiag, implWithOverlay+buildToolDiag)
	// Digit-width read-handle selector control: distinct sentinel sizes verify
	// exact 9/10 and 99/100 boundaries (and post-restart step 152 -> seq 150)
	// for cap, canonical binding, and projected fit binding.
	rbModSizes, err := pc11MeasureModReadTurns("restart_mid_session", "32k_auto", 4096, counter)
	testutil.FailErr(t, "pc11MeasureModReadTurns restart_mid_session", err)
	t.Logf("PC11 restart_mid_session read sizes: 1d(cap=%d bind=%d fit=%d) 2d(cap=%d bind=%d fit=%d) 3d(cap=%d bind=%d fit=%d)",
		rbModSizes.turnCap, rbModSizes.turnBinding, rbModSizes.turnFitBinding,
		rbModSizes.turnCap2, rbModSizes.turnBinding2, rbModSizes.turnFitBinding2,
		rbModSizes.turnCap3, rbModSizes.turnBinding3, rbModSizes.turnFitBinding3)
	sentinelOcc := pc11ScriptedOccurrenceSizes{
		catModTurnCap:         101,
		catModTurnCap2:        202,
		catModTurnCap3:        303,
		catModTurnBinding:     111,
		catModTurnBinding2:    222,
		catModTurnBinding3:    333,
		catModTurnFitBinding:  121,
		catModTurnFitBinding2: 232,
		catModTurnFitBinding3: 343,
	}
	for _, tc := range []struct {
		step     int
		wantCap  int
		wantBind int
		wantFit  int
	}{
		{step: 10, wantCap: 101, wantBind: 111, wantFit: 121},  // cmdSeq=9 (1-digit)
		{step: 11, wantCap: 202, wantBind: 222, wantFit: 232},  // cmdSeq=10 (2-digit)
		{step: 100, wantCap: 202, wantBind: 222, wantFit: 232}, // cmdSeq=99 (2-digit)
		{step: 101, wantCap: 303, wantBind: 333, wantFit: 343}, // cmdSeq=100 (3-digit)
		{step: 152, wantCap: 303, wantBind: 333, wantFit: 343}, // post-restart cmdSeq=150 (3-digit)
	} {
		gotCap, _ := pc11ScriptedCoordinatorTurnTokens("restart_mid_session", tc.step, 300, sentinelOcc)
		gotBind := pc11ScriptedCoordinatorTurnBindingTokens("restart_mid_session", tc.step, 300, sentinelOcc)
		gotFit := pc11ScriptedCoordinatorTurnFitBindingTokens("restart_mid_session", tc.step, 300, sentinelOcc)
		if gotCap != tc.wantCap || gotBind != tc.wantBind || gotFit != tc.wantFit {
			t.Fatalf("restart_mid_session step=%d got (cap=%d bind=%d fit=%d), want (%d %d %d)",
				tc.step, gotCap, gotBind, gotFit, tc.wantCap, tc.wantBind, tc.wantFit)
		}
	}
	for _, surfaceID := range []string{"observe_investigate", "implement_investigate"} {
		rdr, rErr := pc11CompileSurfaceToolPlan(surfaceID)
		testutil.FailErr(t, "pc11CompileSurfaceToolPlan "+surfaceID, rErr)
		skItems, sErr := pc11LoadStockSkillsForReader(rdr)
		testutil.FailErr(t, "pc11LoadStockSkillsForReader "+surfaceID, sErr)
		if len(skItems) == 0 {
			t.Fatalf("expected non-empty bundled stock skills for %s", surfaceID)
		}
		for i := 1; i < len(skItems); i++ {
			prev, _ := skItems[i-1]["name"].(string)
			cur, _ := skItems[i]["name"].(string)
			if prev > cur {
				t.Fatalf("stock skills for %s not sorted: %q > %q", surfaceID, prev, cur)
			}
		}
	}
	askBoard, err := pc11RenderBoardOrientationInject("review_short", "observe_investigate", false, askList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject ask", err)
	buildBoard, err := pc11RenderBoardOrientationInject("implementation_long", "implement_investigate", false, buildList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject build", err)
	_, _, _, workerList, err := pc11LoadActiveToolLists()
	testutil.FailErr(t, "pc11LoadActiveToolLists worker", err)
	workerBoard, err := pc11RenderBoardOrientationInject("worker_fanout", "", true, workerList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject worker", err)
	if len(askBoard) == 0 || len(buildBoard) == 0 || len(workerBoard) == 0 {
		t.Fatalf("expected non-empty rendered board orientations: ask=%d build=%d worker=%d", len(askBoard), len(buildBoard), len(workerBoard))
	}
	workerRoundTok, err := pc11CountWorkerRoundInject(counter)
	testutil.FailErr(t, "pc11CountWorkerRoundInject", err)
	if workerRoundTok <= 0 {
		t.Fatalf("expected positive worker-round volatile tail tokens, got %d", workerRoundTok)
	}
	if len(buildBoard) <= len(askBoard) {
		t.Fatalf("expected build board orientation (%d chars) > ask (%d chars)", len(buildBoard), len(askBoard))
	}
	// Replay-host independence control: altering PATH on the
	// evaluating machine must not change the rendered offline board orientation.
	t.Setenv("PATH", "/nonexistent-pc11-path-control")
	askBoardAltEnv, err := pc11RenderBoardOrientationInject("review_short", "observe_investigate", false, askList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject ask alt PATH", err)
	if askBoardAltEnv != askBoard {
		t.Fatalf("board orientation must be invariant to replay-host PATH: len %d vs %d", len(askBoardAltEnv), len(askBoard))
	}
	wfBlock, err := pc11RenderActiveWorkflowInject("implementation_long", "implement_investigate", buildList)
	testutil.FailErr(t, "pc11RenderActiveWorkflowInject", err)
	pendingTS, err := pc11RenderProgressTurnState(progress.ProgressStatePending)
	testutil.FailErr(t, "pc11RenderProgressTurnState pending", err)
	doneTS, err := pc11RenderProgressTurnState(progress.ProgressStateDone)
	testutil.FailErr(t, "pc11RenderProgressTurnState done", err)
	if pendingTS == doneTS {
		t.Fatal("expected pending and done progress turn-state projections to differ")
	}
	// Behavioral comparison against a full standing-plus-state transcript.ProjectFor
	// projection: verify the turn-state row carries host-data projection without
	// duplicating the standing authority notice (no literal wording assertions).
	standingStub := api.Message{
		ID:        "00000000-0000-4000-8000-000000000090",
		Role:      api.MessageRoleSystem,
		Content:   "standing",
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
	}
	stateStub := api.Message{
		ID:        "00000000-0000-4000-8000-000000000091",
		Role:      api.MessageRoleSystem,
		Content:   "state-body",
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}
	fullProj := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{standingStub, stateStub})
	if len(fullProj) != 2 {
		t.Fatalf("expected 2 projected rows for standing+state, got %d", len(fullProj))
	}
	stateWrapperPrefix := strings.TrimSuffix(fullProj[1].Content, "state-body")
	if stateWrapperPrefix == "" {
		t.Fatal("expected non-empty host-data projection prefix from transcript.ProjectFor")
	}
	authNotice := transcript.ContentAuthorityNotice(transcript.AudiencePublisher)
	for label, ts := range map[string]string{"pending": pendingTS, "done": doneTS} {
		if !strings.HasPrefix(ts, stateWrapperPrefix) {
			t.Fatalf("progress turn state (%s) did not match full standing+state ProjectFor framing", label)
		}
		if strings.Contains(ts, authNotice) {
			t.Fatalf("progress turn state (%s) must not duplicate standing authority notice", label)
		}
	}
	// Compaction replacement projection control (request_fit.go:78 vs registry.go:451):
	// fitBindingTok measures unprojected ApplyView output, whereas wireTok measures
	// registry.go:451 transcript.Project output (strictly larger under identical host estimator).
	_, _, repFitEst, repWireEst, err := pc11RenderScriptedCompactionReplacement(
		24576, nil, []pc11HistTurn{{startOrd: 4, rows: 2, readIdx: 1, modIdx: 1, bindingTokens: 226}}, pc11HostEstimateCounter(),
	)
	testutil.FailErr(t, "pc11RenderScriptedCompactionReplacement projection control", err)
	if repWireEst <= repFitEst {
		t.Fatalf("expected registry.go:451 wire projection (%d) > unprojected ApplyView fit (%d)", repWireEst, repFitEst)
	}
	// Empty-stdout command receipt control (program_output_delivery.go:133-144):
	// commands that produce no stdout (e.g. file-redirect write) do not stage a
	// stdout stream and must omit stdout_ref and outputs, whereas non-empty stdout
	// includes both.
	_, emptyOutRaw, err := pc11ProjectCommandResultBlocksWithEffects("call_empty_out", "", "", 10, 1)
	testutil.FailErr(t, "pc11ProjectCommandResultBlocksWithEffects empty stdout", err)
	_, nonEmptyOutRaw, err := pc11ProjectCommandResultBlocksWithEffects("call_nonempty_out", "pkg/mod001.go", "package h48pkg\n", 10, 0)
	testutil.FailErr(t, "pc11ProjectCommandResultBlocksWithEffects non-empty stdout", err)
	emptyJSONStart := strings.Index(emptyOutRaw, "{")
	nonEmptyJSONStart := strings.Index(nonEmptyOutRaw, "{")
	if emptyJSONStart < 0 || nonEmptyJSONStart < 0 {
		t.Fatalf("expected JSON payload in command receipts")
	}
	var emptyPayload, nonEmptyPayload map[string]any
	testutil.FailErr(t, "unmarshal empty-stdout receipt", json.Unmarshal([]byte(emptyOutRaw[emptyJSONStart:]), &emptyPayload))
	testutil.FailErr(t, "unmarshal non-empty-stdout receipt", json.Unmarshal([]byte(nonEmptyOutRaw[nonEmptyJSONStart:]), &nonEmptyPayload))
	if _, hasRef := emptyPayload["stdout_ref"]; hasRef {
		t.Fatalf("empty-stdout command receipt must omit stdout_ref, got %v", emptyPayload["stdout_ref"])
	}
	if _, hasOutputs := emptyPayload["outputs"]; hasOutputs {
		t.Fatalf("empty-stdout command receipt must omit outputs, got %v", emptyPayload["outputs"])
	}
	if _, hasRef := nonEmptyPayload["stdout_ref"]; !hasRef {
		t.Fatalf("non-empty-stdout command receipt must include stdout_ref")
	}
	if _, hasOutputs := nonEmptyPayload["outputs"]; !hasOutputs {
		t.Fatalf("non-empty-stdout command receipt must include outputs")
	}
	// Tool-call argument serialization control (anthropic_wire.go, openai.go,
	// compaction/tokens.go:154): exercise the actual shared write-args helper and
	// occurrence measurement (measurePC11ScriptedOccurrences) against independently
	// marshaled scripted args to verify '>' is HTML-escaped to '\u003e' (+5 bytes),
	// and verify pc11ScriptedCoordinatorTurnBindingBytes computes len(rawTC)+len(body).
	actualWriteArgs, err := pc11ScriptedWriteImplArgsJSON("32k_explicit")
	testutil.FailErr(t, "pc11ScriptedWriteImplArgsJSON", err)
	expectedWriteCall := pc11ScriptedCoordinatorTurnToolCalls("implementation_long", "32k_explicit", 297, 300, 0)
	if len(expectedWriteCall) != 1 {
		t.Fatalf("expected 1 scripted write tool call, got %d", len(expectedWriteCall))
	}
	expectedWriteArgs, err := json.Marshal(expectedWriteCall[0].Args)
	testutil.FailErr(t, "marshal scripted write call args", err)
	if actualWriteArgs != string(expectedWriteArgs) || !strings.Contains(actualWriteArgs, `\u003e`) {
		t.Fatalf("pc11ScriptedWriteImplArgsJSON = %q, want json.Marshal(%q) with \\u003e", actualWriteArgs, string(expectedWriteArgs))
	}
	implOcc, err := measurePC11ScriptedOccurrences("implementation_long", "32k_explicit", "direct_claude", "", 1800, counter)
	testutil.FailErr(t, "measurePC11ScriptedOccurrences write_296 control", err)
	writeUseTok, err := counter.Count("command:" + string(expectedWriteArgs))
	testutil.FailErr(t, "count expected write tool_use", err)
	writeResBlocks, _, err := pc11ProjectCommandResultBlocksWithEffects("call_h48_write_296", "", "", 296, 1)
	testutil.FailErr(t, "project write_296 blocks", err)
	writeResTok, err := counter.Count(writeResBlocks[0])
	testutil.FailErr(t, "count write_296 result", err)
	if implOcc.writeImplTurn != writeUseTok+writeResTok {
		t.Fatalf("occ.writeImplTurn = %d, want json.Marshal tool_use (%d) + empty-stdout receipt (%d) = %d",
			implOcc.writeImplTurn, writeUseTok, writeResTok, writeUseTok+writeResTok)
	}
	sampleCalls := pc11ScriptedCoordinatorTurnToolCalls("restart_mid_session", "32k_auto", 2, 300, 1)
	rawSampleCalls, err := json.Marshal(sampleCalls)
	testutil.FailErr(t, "marshal sample read tool calls", err)
	const sampleBodyBytes = 777
	gotBindingBytes := pc11ScriptedCoordinatorTurnBindingBytes("restart_mid_session", "32k_auto", 2, 300, 1, sampleBodyBytes, pc11ScriptedOccurrenceSizes{})
	if wantBindingBytes := len(rawSampleCalls) + sampleBodyBytes; gotBindingBytes != wantBindingBytes {
		t.Fatalf("pc11ScriptedCoordinatorTurnBindingBytes = %d, want exact len(rawTC)+len(body)=%d", gotBindingBytes, wantBindingBytes)
	}
	// View-generation reset control (compaction.go:322 + stable_cutoff.go:271-272):
	// on uncompacted Boot 2 canonical turns (ord 302 protected opener + 82 exchanges
	// ord 303..466 = 164 rows > allocRows=128), holding wsStart at ord=359 (108 rows
	// <= 128) keeps ord=359, whereas clearing heldWorkOrd on cutoffViewChanged
	// recomputes from minStart (ord=303) and advances onto the 32-row grid at ord=385.
	boot2Canon := make([]pc11HistTurn, 0, 83)
	boot2Canon = append(boot2Canon, pc11HistTurn{startOrd: 302, rows: 1, bindingTokens: 20, bindingBytes: 80, isProtectedIntent: true})
	for i := 0; i < 81; i++ {
		boot2Canon = append(boot2Canon, pc11HistTurn{startOrd: 303 + i*2, rows: 2, bindingTokens: 226, bindingBytes: 940})
	}
	heldIdx359 := 1 + (359-303)/2 // ord=359
	if gotHeld := pc11AdvanceWorkingSetStartWithPending(boot2Canon, heldIdx359, 2, 226, 940, 128, 14745); boot2Canon[gotHeld].startOrd != 359 {
		t.Fatalf("held working set (108 rows <= 128) must hold ord=359, got ord=%d", boot2Canon[gotHeld].startOrd)
	}
	if gotReset := pc11AdvanceWorkingSetStartWithPending(boot2Canon, 1, 2, 226, 940, 128, 14745); boot2Canon[gotReset].startOrd != 385 {
		t.Fatalf("cutoffViewChanged reset on uncompacted Boot 2 originals (164 rows > 128) must advance to ord=385, got ord=%d", boot2Canon[gotReset].startOrd)
	}
	// Tighter foreground fit -> subsequent background scheduling control
	// (stable_cutoff.go:414-437 noteFit): before any view generation reset, a
	// foreground fit advancing heldFitStart to ord=32 must feed heldWorkOrd=32
	// forward so the next BG_PAGE retains ord=32 (not the old pre-fit ord=4) and
	// exposes the omitted prefix for background summarization.
	fgCanon := make([]pc11HistTurn, 25)
	fgCanon[0] = pc11HistTurn{startOrd: 3, rows: 1, bindingTokens: 20, bindingBytes: 80, isProtectedIntent: true}
	for i := 1; i < len(fgCanon); i++ {
		fgCanon[i] = pc11HistTurn{startOrd: 2 + i*2, rows: 2, bindingTokens: 350, bindingBytes: 1450}
	}
	preFitWorkOrd := pc11ResolveWorkingSetStartOrd(fgCanon, 0, 52, 2, 350, 1450, 128, 14745)
	if preFitWorkOrd != 4 {
		t.Fatalf("pre-fit short canonical history must keep working set at ord=4, got %d", preFitWorkOrd)
	}
	postFitHeldWork := pc11NoteFitWorkingSetOrd(fgCanon, 15, preFitWorkOrd) // idx=15 -> ord=32
	if postFitHeldWork != 32 {
		t.Fatalf("noteFit must advance heldWorkOrd to tighter fit ord=32, got %d", postFitHeldWork)
	}
	nextBGWorkOrd := pc11ResolveWorkingSetStartOrd(fgCanon, postFitHeldWork, 52, 2, 350, 1450, 128, 14745)
	if nextBGWorkOrd != 32 {
		t.Fatalf("subsequent BG_PAGE before generation reset must preserve tighter heldWorkOrd=32, got %d", nextBGWorkOrd)
	}
	if wsIdx := pc11MapWorkingSetIndex(fgCanon, nextBGWorkOrd); wsIdx != 15 {
		t.Fatalf("mapped working-set index for ord=32 = %d, want 15", wsIdx)
	}
	// Live applyViewWithSnapshot cutoffViewChanged control (projection.go:256-289 +
	// stable_cutoff.go:271-283): pre-publish supplied history (ord 302 intent +
	// 66 prior exchanges ord 331..462 + 2 pending rows ord 463..464 = 134 rows > 128)
	// hits cutoffViewChanged (held=0), computes and persists workStart=385 in the
	// same update, so the next BG_PAGE on the compacted view (110 rows) reads
	// heldWorkOrd=385.
	prePublishBoot2 := make([]pc11HistTurn, 0, 68)
	prePublishBoot2 = append(prePublishBoot2,
		pc11HistTurn{startOrd: 0, rows: 2, bindingTokens: 400, bindingBytes: 1600, isSummary: true},
		pc11HistTurn{startOrd: 302, rows: 1, bindingTokens: 20, bindingBytes: 80, isProtectedIntent: true},
	)
	for i := 0; i < 66; i++ {
		prePublishBoot2 = append(prePublishBoot2, pc11HistTurn{startOrd: 331 + i*2, rows: 2, bindingTokens: 226, bindingBytes: 940})
	}
	if gotApplyOrd := pc11ResolveWorkingSetStartOrd(prePublishBoot2, 0, 463, 2, 226, 940, 128, 14745); gotApplyOrd != 385 {
		t.Fatalf("applyViewWithSnapshot cutoffViewChanged on pre-publish history (134 rows > 128) must compute and persist ord=385, got %d", gotApplyOrd)
	}

	// Working-set post-append + 32-row grid anchor control (stable_cutoff.go:88-113):
	// 64 body turns (128 rows, ord 2..129) fit within allocRows=128 before append,
	// but adding 2 pending rows (total 130 > 128) must advance and snap to the
	// PrefixGridRowStep=32 canonical ordinal boundary (startOrd == 32, index 16).
	wsGridTurns := make([]pc11HistTurn, 65)
	wsGridTurns[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 18, isProtectedIntent: true}
	for i := 1; i < len(wsGridTurns); i++ {
		wsGridTurns[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 226}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsGridTurns, 1, 0, 0, 0, 128, 16384); got != 1 {
		t.Fatalf("pre-append 128-row working set must hold at 1, got %d", got)
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsGridTurns, 1, 2, 226, 0, 128, 16384); got != 16 || wsGridTurns[got].startOrd != 32 {
		t.Fatalf("post-append 130-row working set must snap to 32-row grid anchor (idx=16 ord=32), got idx=%d ord=%d", got, wsGridTurns[got].startOrd)
	}
	// Negative control 1 (sparse history): an ordinal gap in [floor..end) disables
	// denseGridAnchorEligible backward snapping (stable_cutoff.go:145,175-185).
	wsSparseTurns := slices.Clone(wsGridTurns)
	for i := 30; i < len(wsSparseTurns); i++ {
		wsSparseTurns[i].startOrd += 4
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsSparseTurns, 1, 2, 226, 0, 128, 16384); got != 18 {
		t.Fatalf("sparse history must reject backward grid snap and keep pick=18, got %d", got)
	}
	// Negative control 2 (token-limited short window): 26 turns (i=1..25, 411 tok each)
	// with allocTokens=6000 -> floor=13 (floorRows=28 including pending < 32+2=34,
	// gridWindowCapable=false) and pick=17 (ord=34). An eligible anchor at ord=32 (idx=16)
	// exists except for window size, so the unsnapped pick=17 must be returned.
	wsShortTurns := make([]pc11HistTurn, 26)
	wsShortTurns[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true}
	for i := 1; i < len(wsShortTurns); i++ {
		wsShortTurns[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 411}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsShortTurns, 1, 2, 411, 0, 128, 6000); got != 17 {
		t.Fatalf("token-limited short window (floorRows < 34) must keep unsnapped pick=17, got idx=%d (ord=%d)", got, wsShortTurns[got].startOrd)
	}
	// Negative control 3 (half-reserve boundary with floor < anchor < pick and dense history):
	// 39 turns (i=1..39, 400 tok each) + pending 400 = 16000 tok; suffix at index i costs
	// (40-i+1)*400, so anchor=16 (ord=32) costs 25*400=10000; reserve=2048, halfReserve=1024.
	// - allocTokens=11023: headroom=1023 < 1024 -> rejects backward snap, keeps pick=19.
	// - allocTokens=11024: headroom=1024 >= 1024 -> accepts backward snap to idx=16 (ord=32).
	wsTightRes := make([]pc11HistTurn, 40)
	wsTightRes[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true}
	for i := 1; i < len(wsTightRes); i++ {
		wsTightRes[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 400}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsTightRes, 1, 2, 400, 0, 128, 11023); got != 19 {
		t.Fatalf("insufficient half-reserve (1023 < 1024) must reject backward snap and keep pick=19, got idx=%d", got)
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsTightRes, 1, 2, 400, 0, 128, 11024); got != 16 || wsTightRes[got].startOrd != 32 {
		t.Fatalf("sufficient half-reserve (1024 >= 1024) must accept backward snap to idx=16 (ord=32), got idx=%d (ord=%d)", got, wsTightRes[got].startOrd)
	}
	// Negative control 4 (protected-only overflow): when only the protected latest exchange
	// fits within alloc, advance to len(histTurns) with pending or len(histTurns)-1 without.
	wsProtOnly := []pc11HistTurn{
		{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true},
		{startOrd: 2, rows: 2, bindingTokens: 400},
		{startOrd: 4, rows: 2, bindingTokens: 400},
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsProtOnly, 1, 2, 400, 0, 128, 500); got != len(wsProtOnly) {
		t.Fatalf("pending protected-only overflow must advance to len(histTurns)=%d, got %d", len(wsProtOnly), got)
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsProtOnly, 1, 0, 0, 0, 128, 500); got != len(wsProtOnly)-1 {
		t.Fatalf("non-pending protected-only overflow must advance to len(histTurns)-1=%d, got %d", len(wsProtOnly)-1, got)
	}
	// Exact bindingBytes control (canonical_window.go:353-369): tool-call JSON bytes
	// exceeding tokens*4 trigger cutoffLimitBytes even when rows and tokens stay within alloc.
	wsByteBound := make([]pc11HistTurn, 11)
	wsByteBound[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true}
	for i := 1; i < len(wsByteBound); i++ {
		wsByteBound[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 200, bindingBytes: 900}
	}
	// 10 turns * 200 tok = 2000 <= 2100 tok, 20 rows <= 128 rows,
	// but 10 * 900 B = 9000 B > allocBytes (2100*4 = 8400 B).
	if got := pc11AdvanceWorkingSetStartWithPending(wsByteBound, 1, 0, 0, 0, 128, 2100); got <= 1 {
		t.Fatalf("bindingBytes exceeding allocBytes (9000 > 8400) must advance working set despite tokens <= allocTokens, got %d", got)
	}
	// Post-compaction protected-opener exclusion control (working_set.go:212-216):
	// after summary sits at idx 0 and protected opener (ord=1) at idx 1, dense body
	// starting at idx 2 (ord=64..) must exclude opener and still allow dense 32-row grid snap.
	wsPostCompact := make([]pc11HistTurn, 66)
	wsPostCompact[0] = pc11HistTurn{startOrd: 0, rows: 2, bindingTokens: 400, isSummary: true}
	wsPostCompact[1] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 18, isProtectedIntent: true}
	for i := 2; i < len(wsPostCompact); i++ {
		wsPostCompact[i] = pc11HistTurn{startOrd: 64 + (i-2)*2, rows: 2, bindingTokens: 226}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsPostCompact, 1, 2, 226, 0, 128, 16384); got != 18 || wsPostCompact[got].startOrd != 96 {
		t.Fatalf("post-compaction working set must skip protected opener (ord=1) and snap dense body to ord=96 (idx=18), got idx=%d ord=%d", got, wsPostCompact[got].startOrd)
	}
	// Tight-boundary omission-refit control (deterministic_fit.go:30 + request_fit.go:491-507):
	// use minTailRows=4 (blockCap=1 on 6 body rows) so 32-row block rounding cannot
	// mask the drop count; at fgBudget=950, pass 0 (om=0) drops 1 turn (820 <= 850),
	// then pass 1 with active omission (om=74) + trimNoticeTokens=100 (passBudget=776)
	// forces a 2nd drop (dropWithTrim=2), while trimNoticeTokens=0 (passBudget=876)
	// stays at 1 drop (dropWithoutTrim=1).
	refitTurns := []pc11HistTurn{
		{startOrd: 1, rows: 1, bindingTokens: 20, fitBindingTokens: 20, capTokens: 20, minTokens: 20, isProtectedIntent: true},
		{startOrd: 2, rows: 2, bindingTokens: 400, fitBindingTokens: 400, capTokens: 400, minTokens: 400},
		{startOrd: 4, rows: 2, bindingTokens: 400, fitBindingTokens: 400, capTokens: 400, minTokens: 400},
		{startOrd: 6, rows: 2, bindingTokens: 400, fitBindingTokens: 400, capTokens: 400, minTokens: 400},
	}
	_, _, _, _, _, dropWithTrim, _, omWithTrim, _, err := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 0, 0, refitTurns, 1220, 1220, 1220, 7,
		950, 0, 100, 0, 0, 256, 4, counter,
	)
	testutil.FailErr(t, "pc11ForegroundFitWithOmissionRefit with trim notice", err)
	_, _, _, _, _, dropWithoutTrim, _, omWithoutTrim, _, err := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 0, 0, refitTurns, 1220, 1220, 1220, 7,
		950, 0, 0, 0, 0, 256, 4, counter,
	)
	testutil.FailErr(t, "pc11ForegroundFitWithOmissionRefit without trim notice", err)
	if omWithTrim <= 0 || omWithoutTrim <= 0 || dropWithTrim != 2 || dropWithoutTrim != 1 {
		t.Fatalf("expected trimNoticeTokens deduction alongside active omission notice (om=%d/%d) to yield withTrim=2 withoutTrim=1, got %d/%d",
			omWithTrim, omWithoutTrim, dropWithTrim, dropWithoutTrim)
	}
	if strings.TrimSpace(wfBlock) == "" {
		t.Fatalf("expected non-empty active-workflow inject for build surface implement_investigate")
	}
	spawnBlock, err := pc11RenderImplementSpawnInject("implement_investigate", append(slices.Clone(buildList), "task"))
	testutil.FailErr(t, "pc11RenderImplementSpawnInject", err)
	if strings.TrimSpace(spawnBlock) == "" {
		t.Fatalf("expected non-empty implement-spawn guidance when task is offered")
	}
	if slices.Contains(buildList, "task") {
		t.Fatalf("implement_investigate floor should not include deferred task before request_tools")
	}

	// 2. Conditional source metadata on receipts (decoded JSON, not substring matching):
	//    - Ordinary non-verification command read omits source_revision/source_root_digest
	//      while retaining source_verdict="passed" (program_failure.go:15, batch_interrupted.go:101-103).
	//    - Non-command generic tool (e.g. write_file) retains source_revision and source_root_digest
	//      (batch_interrupted.go:97).
	//    - Both carry host-assigned 13-char NewToolCallID shape ("call_" + 8 hex).
	type decodedToolFeedback struct {
		Invocation struct {
			ID               string `json:"id"`
			Tool             string `json:"tool"`
			ToolCallID       string `json:"tool_call_id"`
			Status           string `json:"status"`
			Invoked          bool   `json:"invoked"`
			SourceRevision   string `json:"source_revision"`
			SourceRootDigest string `json:"source_root_digest"`
			SourceVerdict    string `json:"source_verdict"`
		} `json:"invocation"`
	}
	decodeInvocation := func(projected string) decodedToolFeedback {
		t.Helper()
		const marker = `{"invocation":`
		idx := strings.LastIndex(projected, marker)
		if idx < 0 {
			t.Fatalf("projected tool message missing tool_feedback invocation JSON: %s", projected)
		}
		dec := json.NewDecoder(strings.NewReader(projected[idx:]))
		var out decodedToolFeedback
		if err := dec.Decode(&out); err != nil {
			t.Fatalf("decode tool_feedback invocation JSON: %v", err)
		}
		return out
	}
	wantCallIDLen := len(providerwire.NewToolCallID())
	cmdBlocks, _, err := pc11ProjectCommandResultBlocksForRead("call_rb_002", "pkg/mod002.go", "package h48pkg\nfunc H48Anchor002() string { return \"v-002\" }\n", 2)
	testutil.FailErr(t, "pc11ProjectCommandResultBlocksForRead", err)
	cmdInv := decodeInvocation(cmdBlocks[0]).Invocation
	if cmdInv.SourceRevision != "" || cmdInv.SourceRootDigest != "" {
		t.Fatalf("ordinary command read should omit source_revision/source_root_digest, got rev=%q digest=%q", cmdInv.SourceRevision, cmdInv.SourceRootDigest)
	}
	if cmdInv.SourceVerdict != api.SourceVerdictPassed {
		t.Fatalf("ordinary command read source_verdict = %q, want %q", cmdInv.SourceVerdict, api.SourceVerdictPassed)
	}
	if len(cmdInv.ToolCallID) != wantCallIDLen {
		t.Fatalf("ordinary command read tool_call_id = %q (len=%d), want host NewToolCallID len=%d", cmdInv.ToolCallID, len(cmdInv.ToolCallID), wantCallIDLen)
	}
	genBlocks, err := pc11ProjectGenericToolBlocks("write_file", "call_h48_write", `{"path":"pkg/impl.go","status":"ok"}`)
	testutil.FailErr(t, "pc11ProjectGenericToolBlocks", err)
	genInv := decodeInvocation(genBlocks[0]).Invocation
	if genInv.SourceRevision == "" || genInv.SourceRootDigest == "" {
		t.Fatalf("non-command tool receipt should retain source_revision and source_root_digest, got rev=%q digest=%q", genInv.SourceRevision, genInv.SourceRootDigest)
	}
	if len(genInv.ToolCallID) != wantCallIDLen {
		t.Fatalf("non-command tool tool_call_id = %q (len=%d), want host NewToolCallID len=%d", genInv.ToolCallID, len(genInv.ToolCallID), wantCallIDLen)
	}

	// 3. Scripted compaction continuation populates Execution on command sources
	//    so HasRecordedDetail() is true and RenderContinuation emits recorded details.
	dropped := []pc11HistTurn{
		{capTokens: 350, bindingTokens: 370, startOrd: 4, modIdx: 1, readIdx: 1, rows: 2},
		{capTokens: 350, bindingTokens: 370, startOrd: 6, modIdx: 2, readIdx: 2, rows: 2},
	}
	cont, bindTok, fitBindTok, wireTok, err := pc11RenderScriptedCompactionReplacement(131072, nil, dropped, counter)
	testutil.FailErr(t, "pc11RenderScriptedCompactionReplacement", err)
	// 2 dropped read turns -> 4 sources (assistant + tool per turn).
	if len(cont.Sources) != 4 || cont.Sources[0].HasRecordedDetail() || !cont.Sources[1].HasRecordedDetail() ||
		cont.Sources[1].Execution == nil ||
		cont.Sources[1].Execution.SourceVerdict != api.SourceVerdictPassed ||
		cont.Sources[1].Execution.ProgramState != "completed" ||
		cont.Sources[1].Execution.ExitCode == nil || *cont.Sources[1].Execution.ExitCode != 0 {
		t.Fatalf("continuation sources missing assistant/tool pair or recorded execution details: %+v", cont.Sources)
	}
	if bindTok <= 0 || fitBindTok <= bindTok || wireTok <= 0 {
		t.Fatalf("expected projected fitBindTok (%d) > unprojected bindTok (%d) > 0 and wireTok (%d) > 0", fitBindTok, bindTok, wireTok)
	}
	// Unit-separation control: changing simulator billing counter
	// units changes wireTok ONLY and must leave canonical bindingTok and projected
	// fitBindingTok bit-for-bit identical so billing units never shift a fit boundary.
	altCounter := promptcachesim.NewFixtureCounter("pc11-cmd-proj-alt-char2", func(s string) int {
		return max(1, len(s)/2)
	})
	_, altBindTok, altFitBindTok, altWireTok, err := pc11RenderScriptedCompactionReplacement(131072, nil, dropped, altCounter)
	testutil.FailErr(t, "pc11RenderScriptedCompactionReplacement alt counter", err)
	if altBindTok != bindTok || altFitBindTok != fitBindTok {
		t.Fatalf("changing billing counter shifted host binding/fit units: bind %d->%d, fitBind %d->%d",
			bindTok, altBindTok, fitBindTok, altFitBindTok)
	}
	if altWireTok == wireTok {
		t.Fatalf("expected alt billing counter to change wireTok, got identical %d", altWireTok)
	}
	// Verify recall toolreach carries projected schemas enabling query/history/record
	// recovery clauses (compaction/continuation-record.md:23,30) and renders strictly
	// larger continuation than schema-less Offered(["recall"]).
	recallReach, err := pc11RecallToolReach()
	testutil.FailErr(t, "pc11RecallToolReach", err)
	noSchemaReach := toolreach.Offered([]string{"recall"})
	for _, field := range []string{"query", "history", "history.message_id"} {
		if !recallReach.AcceptsField("recall", field) {
			t.Fatalf("pc11RecallToolReach missing recall schema field %q", field)
		}
		if noSchemaReach.AcceptsField("recall", field) {
			t.Fatalf("schema-less Offered([recall]) unexpectedly accepted field %q", field)
		}
	}
	noSchemaCtx := toolreach.WithRequest(context.Background(), noSchemaReach)
	noSchemaRendered, err := compaction.RenderContinuation(noSchemaCtx, cont, true, 0)
	testutil.FailErr(t, "RenderContinuation without schemas", err)
	schemaCtx := toolreach.WithRequest(context.Background(), recallReach)
	schemaRendered, err := compaction.RenderContinuation(schemaCtx, cont, true, 0)
	testutil.FailErr(t, "RenderContinuation with schemas", err)
	if len(schemaRendered) <= len(noSchemaRendered) {
		t.Fatalf("expected schema-backed recall continuation (%d bytes) > schema-less (%d bytes)", len(schemaRendered), len(noSchemaRendered))
	}

	// Verify stable standing steps under 32k_auto (worker_fanout worker step 2 and
	// review_short coordinator step 2) carry authorizedStandingTransition == false
	// and WriteByTTL[1h] == 0, and reject unearned 1h standing writes (conserving
	// TotalInput / SerializedInputTokens by reclassifying Read -> WriteByTTL[1h]
	// and asserting targeted I10 write_ttl_mismatch/write_ttl_exceeded at the step),
	// while confirming WorkerTaskFinished kick size is invariant across completion order.
	wfCfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	wfManifests, err := BuildAllowanceMatrix(wfCfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	wfManifest, err := lookupAllowanceManifest(wfManifests, "worker_fanout", "32k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest worker_fanout/32k_auto", err)
	wfSched := mustSyntheticTariff(t)
	wfProf := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", wfSched)
	wfWin := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
	wfLabel := "worker_fanout/32k_auto/direct_claude"
	wfPlan, err := buildPC11ScriptedWorkloadPlanFromManifest("worker_fanout", wfWin, "direct_claude", "claude-sonnet-4-6", wfCfg, wfManifest, wfProf, wfSched, counter)
	testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest worker_fanout direct_claude", err)
	wfAligned := make([]pc11AlignedStep, 0, len(wfPlan.steps))
	for i, ps := range wfPlan.steps {
		wfAligned = append(wfAligned, pc11AlignedStep{
			planStep:  ps,
			logicalID: fmt.Sprintf("wf-ctrl-%02d", i+1),
			stepIndex: i + 1,
			route:     "/messages",
			model:     "claude-sonnet-4-6",
		})
	}
	wfRefSteps, wfTierBounds := buildPC11ReferenceStepsFromPlan(wfPlan, wfAligned, wfProf, wfSched)
	worker2Idx := -1
	for i, rs := range wfRefSteps {
		if rs.ProducerKind == modelcall.ProducerWorker && wfAligned[i].planStep.occurrenceIndex == 2 && worker2Idx < 0 {
			worker2Idx = i
		}
	}
	if worker2Idx < 0 {
		t.Fatalf("expected worker_fanout worker step 2 in plan")
	}
	if wfTierBounds[wfRefSteps[worker2Idx].LogicalID].authorizedStandingTransition {
		t.Fatalf("worker_fanout worker step 2 must be a stable standing step")
	}
	if wfRefSteps[worker2Idx].ReferenceBins.WriteByTTL[time.Hour] != 0 {
		t.Fatalf("worker_fanout worker step 2 must allow 0 1h standing write, got %d", wfRefSteps[worker2Idx].ReferenceBins.WriteByTTL[time.Hour])
	}
	makeValidObs := func(steps []WorkloadStepSpec) []CandidateStepObservation {
		obs := make([]CandidateStepObservation, len(steps))
		for i, rs := range steps {
			writes := make(map[time.Duration]int, len(rs.ReferenceBins.WriteByTTL))
			totalW := 0
			for ttl, n := range rs.ReferenceBins.WriteByTTL {
				writes[ttl] = n
				totalW += n
			}
			// Keep synthetic standing/history reads at EligibleDemand so TotalInput
			// stays strictly within the 32k_auto SessionUsableInput (24576) cap.
			readTok := rs.EligibleStandingDemand + rs.EligibleHistoryDemand
			if readTok < rs.MinReadFloor {
				readTok = rs.MinReadFloor
			}
			// Ensure write + read + uncached never exceeds SessionUsableInput on cold
			// authorized-transition steps where ReferenceBins.WriteByTTL[1h] uses the cap.
			if maxW := rs.SessionUsableInput - readTok - rs.ReferenceBins.Uncached; totalW > maxW && maxW >= 0 {
				excess := totalW - maxW
				if w1h := writes[time.Hour]; w1h >= excess {
					writes[time.Hour] = w1h - excess
					totalW -= excess
				}
			}
			hits := make(map[string]bool, len(rs.RequiredTierHits))
			for _, tier := range rs.RequiredTierHits {
				hits[tier] = true
			}
			totalIn := readTok + totalW + rs.ReferenceBins.Uncached
			obs[i] = CandidateStepObservation{
				LogicalID:    rs.LogicalID,
				AttemptIndex: 1,
				StepIndex:    rs.StepIndex,
				CallID:       rs.LogicalID,
				ProducerKind: rs.ProducerKind,
				Route:        rs.Route,
				Model:        rs.Model,
				Bins: promptcachesim.BillingBins{
					TotalInput: totalIn,
					Read:       readTok,
					WriteByTTL: writes,
					Uncached:   rs.ReferenceBins.Uncached,
				},
				TierHits:                    hits,
				WrittenEligibleContentUnits: totalW,
				SerializedInputTokens:       totalIn,
			}
		}
		return obs
	}
	baseReport := EvaluateWorkloadCost(wfLabel, wfRefSteps, makeValidObs(wfRefSteps))
	if len(baseReport.Violations) != 0 {
		t.Fatalf("expected valid synthetic worker_fanout/32k_auto observations to pass with 0 violations, got %+v", baseReport.Violations)
	}
	hasTTLViolationAt := func(rep WorkloadCostReport, wantStep int) bool {
		for _, v := range rep.Violations {
			if v.StepIndex == wantStep && v.Invariant == "I10" && (v.Cause == "write_ttl_mismatch" || v.Cause == "write_ttl_exceeded") {
				return true
			}
		}
		return false
	}
	excessWorkerObs := makeValidObs(wfRefSteps)
	if excessWorkerObs[worker2Idx].Bins.Read < 256 {
		t.Fatalf("expected worker step 2 positive read balance >= 256 before reclassification, got %d", excessWorkerObs[worker2Idx].Bins.Read)
	}
	excessWorkerObs[worker2Idx].Bins.Read -= 256
	excessWorkerObs[worker2Idx].Bins.WriteByTTL[time.Hour] = 256
	excessWorkerObs[worker2Idx].WrittenEligibleContentUnits += 256
	excessWorkerReport := EvaluateWorkloadCost(wfLabel, wfRefSteps, excessWorkerObs)
	if !hasTTLViolationAt(excessWorkerReport, wfRefSteps[worker2Idx].StepIndex) {
		t.Fatalf("expected I10 write_ttl_mismatch/write_ttl_exceeded at stable worker_fanout worker step %d, got %+v",
			wfRefSteps[worker2Idx].StepIndex, excessWorkerReport.Violations)
	}
	kickRoot := configlayout.FindModuleRoot()
	if kickRoot == "" {
		t.Fatal("configlayout.FindModuleRoot returned empty")
	}
	kickEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickRoot})
	var kickSizes []int
	for _, spec := range []struct{ worker, file, anchor, handle string }{
		{"worker-a", "worker_a.go", "WorkerAnchorA", "00000000-0000-4000-8000-000000000091"},
		{"worker-b", "worker_b.go", "WorkerAnchorB", "00000000-0000-4000-8000-000000000092"},
		{"worker-c", "worker_c.go", "WorkerAnchorC", "00000000-0000-4000-8000-000000000093"},
	} {
		brief := fmt.Sprintf("Inspected %s and verified %s.", spec.file, spec.anchor)
		proof := workercompletion.WorkerCompletionProof{SurveyTools: []string{"command"}, ReceiptCount: 1}
		rep := workercompletion.EnrichWorkerCompletionReport(workercompletion.WorkerCompletionReport{
			LegStatus: "complete", Brief: brief, ObjectivesMet: []string{"inspect " + spec.file},
		}, proof, string(api.WorkerSummaryStatusComplete))
		dig := workercompletion.FormatWorkerDigest(orchestration.ProfileRepoResearcher, spec.worker, string(api.WorkerSummaryStatusComplete), brief, proof, rep)
		rendered, rErr := kickEngine.Render(context.Background(), "guidance/coordinator-worker-task-finished", map[string]any{
			"progress_closure_armed":      true,
			"progress_open_items":         1,
			"profile_has_update_progress": true,
			"profile_has_wait":            true,
			"profile_has_task":            true,
			"siblings_in_flight":          0,
			"results_pending":             0,
			"worker_digest":               dig,
			"worker_result": map[string]any{
				"worker":        spec.worker,
				"leg_status":    "complete",
				"result_handle": spec.handle,
				"acknowledged":  false,
			},
		})
		testutil.FailErr(t, "render WorkerTaskFinished "+spec.worker, rErr)
		tok, cErr := counter.Count(strings.TrimSpace(rendered))
		testutil.FailErr(t, "count WorkerTaskFinished "+spec.worker, cErr)
		kickSizes = append(kickSizes, tok)
	}
	if kickSizes[0] == 0 || kickSizes[0] != kickSizes[1] || kickSizes[1] != kickSizes[2] {
		t.Fatalf("expected WorkerTaskFinished kick size invariant across completion order, got %v", kickSizes)
	}
}

// TestPC11BackgroundUnderTargetAndBillingInvariance verifies:
//  1. Canonical under_target suppression (compaction.go:80-90, compactor.go:119-122,
//     attempt_control.go:136-145): high calibrated usage with
//     nonempty eligible history, no row pressure, and canonical tokens <= targetTokens
//     returns reason="under_target" and suppresses repeat attempts for 32 rows;
//     row pressure overrides maxTokens to workingTokens-1 so adoption can proceed.
//  2. Downstream billing-unit invariance: replacing the simulator
//     billing counter (char/2) in buildPC11ScriptedWorkloadPlanFromManifest changes
//     wire billing caps ONLY and leaves authorizedCutSteps bit-for-bit identical.
func TestPC11BackgroundUnderTargetAndBillingInvariance(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	policy := pc11DeclaredCompactionPolicy{
		budgetTriggerPct:         45,
		targetTokensPct:          35,
		hardCeilingPct:           85,
		pruneProtectTailMessages: 8,
		keepRecentMessages:       16,
		messageSlice:             80,
		summaryMessageTokens:     512,
		sessionMinSavingsTokens:  256,
		minSavingsPct:            25,
	}
	// 1. High calibrated usage (32k * 45% = 14745 crossed via large standing overhead),
	// nonempty eligible slice (10 turns = 20 rows before wsStart), no row pressure,
	// canonical workingTokens = 9410 <= targetTokens = 11468 -> under_target + suppress.
	turns := make([]pc11HistTurn, 0, 26)
	turns = append(turns, pc11HistTurn{capTokens: 160, bindingTokens: 160, rows: 1, isProtectedIntent: true})
	for i := 0; i < 25; i++ {
		turns = append(turns, pc11HistTurn{capTokens: 370, bindingTokens: 370, rows: 2})
	}
	workingTokens := 160 + 25*370 // 9410 <= 11468
	workingRows := 1 + 25*2       // 51
	targetTokens := 32768 * 35 / 100
	calBudget := pc11BackgroundBudgetTokens(true, workingTokens, 32000, 18000, 32768)
	if calBudget*100 < 32768*45 {
		t.Fatalf("expected calibrated budget %d to cross 45%% of 32768", calBudget)
	}
	drops, adopt, suppress, reason := pc11EvaluateBackgroundCompactionAttempt(
		workingTokens, workingRows, targetTokens, false, turns, 12, policy,
	)
	if adopt || drops != 0 || !suppress || reason != "under_target" {
		t.Fatalf("under_target control: got drops=%d adopt=%v suppress=%v reason=%q, want 0/false/true/under_target",
			drops, adopt, suppress, reason)
	}
	if pc11AttemptAdmitted(51, 51+30) {
		t.Fatal("expected under_target suppression to block retry at +30 rows")
	}
	if !pc11AttemptAdmitted(51, 51+32) {
		t.Fatal("expected under_target suppression to lift at +32 rows")
	}
	// Contrast: under row pressure at the same workingTokens <= targetTokens,
	// compaction.go:82 lowers maxTokens to workingTokens-1 so reduction proceeds.
	rowDrops, rowAdopt, rowSuppress, rowReason := pc11EvaluateBackgroundCompactionAttempt(
		workingTokens, workingRows, targetTokens, true, turns, 12, policy,
	)
	if !rowAdopt || rowDrops == 0 || rowSuppress || rowReason != "adopted" {
		t.Fatalf("row-pressure contrast: got drops=%d adopt=%v suppress=%v reason=%q, want >0/true/false/adopted",
			rowDrops, rowAdopt, rowSuppress, rowReason)
	}

	// 2. Reclaimable-space vs insufficient-savings suppression distinction
	//    (session_reduction.go:34-37,64-80; attempt_control.go:136-145):
	//    - Small eligible slice (200 tokens < minReplacement + 256): fails even minimal
	//      replacement -> insufficient_reclaimable_space, DOES suppress retries.
	//    - Larger eligible slice (600 tokens: clears minimal replacement + 256, but fails
	//      full 512-token rendered replacement + 256) -> insufficient_savings, does NOT suppress.
	reclaimableTurns := make([]pc11HistTurn, 0, 12)
	reclaimableTurns = append(reclaimableTurns, pc11HistTurn{capTokens: 160, bindingTokens: 160, rows: 1, isProtectedIntent: true})
	reclaimableTurns = append(reclaimableTurns, pc11HistTurn{capTokens: 200, bindingTokens: 200, rows: 2}) // eligible before wsStart=2
	for i := 0; i < 10; i++ {
		reclaimableTurns = append(reclaimableTurns, pc11HistTurn{capTokens: 1200, bindingTokens: 1200, rows: 2})
	}
	if d, a, s, r := pc11EvaluateBackgroundCompactionAttempt(12360, 23, targetTokens, false, reclaimableTurns, 2, policy); a || d != 0 || !s || r != "insufficient_reclaimable_space" {
		t.Fatalf("insufficient_reclaimable_space control: got d=%d a=%v s=%v r=%q, want 0/false/true/insufficient_reclaimable_space", d, a, s, r)
	}
	reclaimableTurns[1] = pc11HistTurn{capTokens: 600, bindingTokens: 600, rows: 2}
	if d, a, s, r := pc11EvaluateBackgroundCompactionAttempt(12760, 23, targetTokens, false, reclaimableTurns, 2, policy); a || d != 0 || s || r != "insufficient_savings" {
		t.Fatalf("insufficient_savings control: got d=%d a=%v s=%v r=%q, want 0/false/false/insufficient_savings", d, a, s, r)
	}

	// 3. Downstream billing-unit invariance across full buildPC11ScriptedWorkloadPlanFromManifest.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	win32k := host48WindowSpec{
		ID:           "32k_auto",
		WindowTokens: 32768,
		WindowSource: compaction.WindowSourceAuto,
	}
	manifest, err := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest", err)
	sched := mustSyntheticTariff(t)
	profile := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", sched)
	stdCounter, err := promptcachesim.CounterForModel("claude-sonnet-4-6")
	testutil.FailErr(t, "CounterForModel", err)
	altCounter := promptcachesim.NewFixtureCounter("pc11-plan-alt-char2", func(s string) int {
		return max(1, len(s)/2)
	})
	planStd, err := buildPC11ScriptedWorkloadPlanFromManifest("implementation_long", win32k, "direct_claude", "claude-sonnet-4-6", cfg, manifest, profile, sched, stdCounter)
	testutil.FailErr(t, "plan with standard counter", err)
	planAlt, err := buildPC11ScriptedWorkloadPlanFromManifest("implementation_long", win32k, "direct_claude", "claude-sonnet-4-6", cfg, manifest, profile, sched, altCounter)
	testutil.FailErr(t, "plan with alt counter", err)
	if len(planStd.authorizedCutSteps) == 0 {
		t.Fatal("expected compacting 32k_auto plan to authorize cuts")
	}
	if len(planStd.authorizedCutSteps) != len(planAlt.authorizedCutSteps) {
		t.Fatalf("billing counter changed cut count: std=%d alt=%d", len(planStd.authorizedCutSteps), len(planAlt.authorizedCutSteps))
	}
	for i := range planStd.authorizedCutSteps {
		if planStd.authorizedCutSteps[i] != planAlt.authorizedCutSteps[i] {
			t.Fatalf("billing counter shifted cut[%d]: std=%+v alt=%+v", i, planStd.authorizedCutSteps[i], planAlt.authorizedCutSteps[i])
		}
	}
	// Verify billing counter actually changed wire billing caps (not a no-op).
	if planStd.steps[2].newHistoryCapTokens == planAlt.steps[2].newHistoryCapTokens {
		t.Fatalf("expected alt billing counter to change wire newHistoryCapTokens, got identical %d", planStd.steps[2].newHistoryCapTokens)
	}

	// 4. Post-compaction spliced view.Messages shared transcript estimate control
	//    (working_set.go:233-252 planViewSplice, projection.go:155-164,293-300,
	//    request_fit.go:103, turn_request.go:184):
	//    - Turns before wsStart with endOrd <= viewCoveredThroughOrd come from
	//      view.Messages (unprojected driverTokens = 411) for BOTH request_fit and
	//      turn_request.
	//    - Turns appended AFTER viewCoveredThroughOrd (endOrd > covered) remain
	//      canonical/projected (fitDriverTokens = 356) EVEN when wsStart advances
	//      past them without another publication!
	splicedTurns := []pc11HistTurn{
		{capTokens: 765, bindingTokens: 765, fitBindingTokens: 1200, startOrd: 0, rows: 2, isSummary: true},
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 100, rows: 2}, // covered (100..101 <= 103)
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 102, rows: 2}, // covered (102..103 <= 103)
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 104, rows: 2}, // appended post-publication (104..105 > 103)
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 106, rows: 2}, // trailing working set
	}
	_, estNoView, projNoView, _, _, _, _, _ := pc11VisibleTurns(splicedTurns, 0, 4, 0)
	_, estWithCovered, projWithCovered, _, _, _, _, _ := pc11VisibleTurns(splicedTurns, 0, 4, 103)
	// wsStart=4 places turns 1, 2, AND post-publication turn 3 before wsStart,
	// but covered=103 caps the splice at turns 1 & 2 ONLY (delta = +2*(411-356) = +110,
	// NOT +3*55 = +165!), while visProjectedFitDriver stays at projected estNoView
	// matching Registry.RequestBudget's transcript.Project (model_metadata.go:200).
	if estWithCovered-estNoView != 2*(411-356) {
		t.Fatalf("expected covered=103 to cap splice at 2 turns (+110), got +%d", estWithCovered-estNoView)
	}
	if projNoView != estNoView || projWithCovered != estNoView {
		t.Fatalf("visProjectedFitDriver must stay projected (%d) across spliced views, got noView=%d covered=%d", estNoView, projNoView, projWithCovered)
	}
	// If covered later advances to 105 on a new publication, turn 3 enters the splice (+165).
	_, estWithNewPub, _, _, _, _, _, _ := pc11VisibleTurns(splicedTurns, 0, 4, 105)
	if estWithNewPub-estNoView != 3*(411-356) {
		t.Fatalf("expected covered=105 to include turn 3 (+165), got +%d", estWithNewPub-estNoView)
	}
	// Conservation across a mixed splice boundary: with positive
	// ordinals (100..106), the 32-row ordinal grid rounds up and drops all 3
	// unprotected turns before the trailing turn (2 spliced 411 + 1 post-publication
	// 356 = 1178), leaving postDropDriver equal to the recomputed sum over surviving
	// visible turns while leaving canonical splicedTurns unmodified.
	visMixed, mixedDriver, _, mixedCap, mixedMin, _, mixedRows, _ := pc11VisibleTurns(splicedTurns, 0, 4, 103)
	keptMixed, postDropDriver, _, _, _, droppedMixed := pc11DropForegroundFitTurns(
		visMixed, mixedDriver, mixedCap, mixedMin, mixedRows,
		mixedDriver-411, mixedRows, 2,
	)
	if droppedMixed != 3 {
		t.Fatalf("expected mixed-splice drop to drop 3 turns across 32-row grid boundary, got %d", droppedMixed)
	}
	recomputedKept := 0
	for _, kt := range keptMixed {
		recomputedKept += kt.fitDriverTokens()
	}
	wantPostDrop := mixedDriver - (2*411 + 356)
	if postDropDriver != recomputedKept || postDropDriver != wantPostDrop {
		t.Fatalf("mixed-splice conservation failed: postDropDriver=%d recomputed=%d want=%d",
			postDropDriver, recomputedKept, wantPostDrop)
	}
	if splicedTurns[1].fitBindingTokens != 356 {
		t.Fatalf("canonical splicedTurns[1].fitBindingTokens mutated to %d, want 356", splicedTurns[1].fitBindingTokens)
	}

	// 7. Synthesis settlement vs post-synthesis no-reduction (attempt_control.go:149-161):
	//    - successful synthesis (insufficient_savings handed off to synthesis
	//      which publishes -> synthesisPublished=true) clears suppression
	//      immediately (no 32-row suppression),
	//    - post-synthesis no-reduction (synthesisPublished=false, e.g.
	//      UtilityCallsDisabled) settles attemptNoReduction and suppresses
	//      until >= 32 appended rows.
	if sup := pc11SettleBackgroundAttempt(129, false, false, "insufficient_savings", true); sup != 0 || !pc11AttemptAdmitted(sup, 131) {
		t.Fatalf("successful synthesis must not suppress retries: sup=%d admitted=%t", sup, pc11AttemptAdmitted(sup, 131))
	}
	postSynthSup := pc11SettleBackgroundAttempt(129, false, false, "insufficient_savings", false)
	if postSynthSup != 129 {
		t.Fatalf("post-synthesis insufficient_savings should record passOrd=129, got %d", postSynthSup)
	}
	if pc11AttemptAdmitted(postSynthSup, 129+31) {
		t.Fatalf("post-synthesis suppression must block at +31 rows (< 32)")
	}
	if !pc11AttemptAdmitted(postSynthSup, 129+32) {
		t.Fatalf("post-synthesis suppression must resume at +32 rows (>= 32)")
	}
}

// pc11StepTurnStateTokens models the SeedProgress turn-state lifecycle
// (host_48cell_matrix_test.go:963-970,1075,1378; progress_receipt.go:14-45):
//   - implementation_long: pending on steps 1..totalCoord-3 (seq 2..298),
//     suppressed (0) on step totalCoord-2 (seq 299, update_progress response),
//     done on steps totalCoord-1..totalCoord (seq 300..301).
//   - worker_fanout: pending on steps 1..3 (seq 2..4), suppressed (0) on step 4
//     (update_progress response).
func pc11StepTurnStateTokens(workload string, step, totalCoord int, src, providerSrc pc11ExecutableSourceCounts) (wireTok, fitTok, provTok int) {
	switch workload {
	case "implementation_long":
		switch {
		case step <= totalCoord-3:
			return src.turnStatePending, src.fitTurnStatePending, providerSrc.turnStatePending
		case step == totalCoord-2:
			return 0, 0, 0
		default:
			return src.turnStateDone, src.fitTurnStateDone, providerSrc.turnStateDone
		}
	case "worker_fanout":
		switch {
		case step <= 3:
			return src.turnStatePending, src.fitTurnStatePending, providerSrc.turnStatePending
		case step == 4:
			return src.turnStateFanoutAck, src.fitTurnStateFanoutAck, providerSrc.turnStateFanoutAck
		default:
			return src.turnStateFanoutSynth, src.fitTurnStateFanoutSynth, providerSrc.turnStateFanoutSynth
		}
	default:
		return 0, 0, 0
	}
}
