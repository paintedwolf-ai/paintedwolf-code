package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
)

type SessionLimits struct {
	MaxIterations                 int     `yaml:"max_iterations" json:"max_iterations"`
	MaxToolResultBytes            int     `yaml:"max_tool_result_bytes" json:"max_tool_result_bytes"`
	MaxToolSpillBytes             int     `yaml:"max_tool_spill_bytes" json:"max_tool_spill_bytes"`
	SessionSpendCeilingUSD        float64 `yaml:"session_spend_ceiling_usd" json:"session_spend_ceiling_usd"`
	SpendWarningRatio             float64 `yaml:"spend_warning_ratio" json:"spend_warning_ratio"`
	SpendCeilingEnabled           bool    `yaml:"spend_ceiling_enabled" json:"spend_ceiling_enabled"`
	SpendSoftStop                 *bool   `yaml:"spend_soft_stop" json:"spend_soft_stop,omitempty"`
	CoordinatorLoop               *bool   `yaml:"coordinator_loop" json:"coordinator_loop,omitempty"`
	MaxCoordinatorLoopCycles      int     `yaml:"max_coordinator_loop_cycles" json:"max_coordinator_loop_cycles,omitempty"`
	OverlayPromoteMaxIterations   int     `yaml:"overlay_promote_max_iterations" json:"overlay_promote_max_iterations,omitempty"`
	LLMTurnTimeoutSec             int     `yaml:"llm_turn_timeout_sec" json:"llm_turn_timeout_sec"`
	LLMStreamStallTimeoutSec      int     `yaml:"llm_stream_stall_timeout_sec" json:"llm_stream_stall_timeout_sec"`
	CoordinatorHostTurnTimeoutSec int     `yaml:"coordinator_host_turn_timeout_sec" json:"coordinator_host_turn_timeout_sec"`
	CoordinatorMaxSleepSec        int     `yaml:"coordinator_max_sleep_sec" json:"coordinator_max_sleep_sec"`
	AwaitParentWorkersTimeoutSec  int     `yaml:"await_parent_workers_timeout_sec" json:"await_parent_workers_timeout_sec"`
}

var (
	bundledSessionOnce sync.Once
	bundledSession     SessionLimits
	bundledSessionErr  error
)

// Invalid bundled limits stop startup.
func DefaultSessionLimits() SessionLimits {
	bundledSessionOnce.Do(func() {
		bundledSession, bundledSessionErr = loadBundledSessionLimits()
	})
	if bundledSessionErr != nil {
		panic(bundledSessionErr)
	}
	return bundledSession
}

func loadBundledSessionLimits() (SessionLimits, error) {
	data, err := config.Read(config.SessionLimits)
	if err != nil {
		return SessionLimits{}, fmt.Errorf("read bundled session limits: %w", err)
	}
	var cfg SessionLimits
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return SessionLimits{}, fmt.Errorf("parse bundled session limits: %w", err)
	}
	if cfg.CoordinatorLoop == nil {
		on := true
		cfg.CoordinatorLoop = &on
	}
	return cfg, nil
}

// MergeSessionLimits overlays non-zero/non-nil fields from overlay onto base.
func MergeSessionLimits(base, overlay SessionLimits) SessionLimits {
	out := base
	if overlay.MaxIterations > 0 {
		out.MaxIterations = overlay.MaxIterations
	}
	if overlay.MaxToolResultBytes > 0 {
		out.MaxToolResultBytes = overlay.MaxToolResultBytes
	}
	if overlay.MaxToolSpillBytes > 0 {
		out.MaxToolSpillBytes = overlay.MaxToolSpillBytes
	}
	// Project overlays can only tighten the device spend ceiling.
	if overlay.SessionSpendCeilingUSD > 0 &&
		(out.SessionSpendCeilingUSD <= 0 || overlay.SessionSpendCeilingUSD < out.SessionSpendCeilingUSD) {
		out.SessionSpendCeilingUSD = overlay.SessionSpendCeilingUSD
	}
	if overlay.SpendCeilingEnabled {
		out.SpendCeilingEnabled = true
	}
	// Project overlays can only disable the device soft stop.
	if overlay.SpendSoftStop != nil && !*overlay.SpendSoftStop {
		off := false
		out.SpendSoftStop = &off
	}
	if overlay.SpendWarningRatio >= 0.1 && overlay.SpendWarningRatio <= 0.95 {
		out.SpendWarningRatio = overlay.SpendWarningRatio
	}
	if overlay.CoordinatorLoop != nil {
		out.CoordinatorLoop = overlay.CoordinatorLoop
	}
	if overlay.MaxCoordinatorLoopCycles > 0 {
		out.MaxCoordinatorLoopCycles = overlay.MaxCoordinatorLoopCycles
	}
	if overlay.OverlayPromoteMaxIterations > 0 {
		out.OverlayPromoteMaxIterations = overlay.OverlayPromoteMaxIterations
	}
	if overlay.LLMTurnTimeoutSec > 0 {
		out.LLMTurnTimeoutSec = overlay.LLMTurnTimeoutSec
	}
	if overlay.LLMStreamStallTimeoutSec > 0 {
		out.LLMStreamStallTimeoutSec = overlay.LLMStreamStallTimeoutSec
	}
	if overlay.CoordinatorHostTurnTimeoutSec > 0 {
		out.CoordinatorHostTurnTimeoutSec = overlay.CoordinatorHostTurnTimeoutSec
	}
	if overlay.CoordinatorMaxSleepSec > 0 {
		out.CoordinatorMaxSleepSec = overlay.CoordinatorMaxSleepSec
	}
	if overlay.AwaitParentWorkersTimeoutSec > 0 {
		out.AwaitParentWorkersTimeoutSec = overlay.AwaitParentWorkersTimeoutSec
	}
	return NormalizeSessionLimits(out)
}

type projectLimitRule struct {
	fields []string
	apply  func(overlay *SessionLimits, request, global SessionLimits)
}

// projectLimitRules are the only limits a project overlay holds, keyed by their
// settings patch fields. Every other limit is a device setting.
var projectLimitRules = []projectLimitRule{
	{[]string{"session_spend_ceiling_nano_usd", "spend_ceiling_enabled"}, func(overlay *SessionLimits, request, global SessionLimits) {
		globalArmed := global.SpendCeilingEnabled && global.SessionSpendCeilingUSD > 0
		if !globalArmed || request.SessionSpendCeilingUSD < global.SessionSpendCeilingUSD {
			overlay.SessionSpendCeilingUSD = request.SessionSpendCeilingUSD
			overlay.SpendCeilingEnabled = true
		}
	}},
	{[]string{"spend_warning_ratio"}, func(overlay *SessionLimits, request, global SessionLimits) {
		if request.SpendWarningRatio >= 0.1 && request.SpendWarningRatio <= 0.95 &&
			request.SpendWarningRatio != global.SpendWarningRatio {
			overlay.SpendWarningRatio = request.SpendWarningRatio
		}
	}},
	{[]string{"spend_soft_stop"}, func(overlay *SessionLimits, request, global SessionLimits) {
		if request.SpendSoftStop != nil && !*request.SpendSoftStop && global.SpendSoftStopEnabled() {
			off := false
			overlay.SpendSoftStop = &off
		}
	}},
}

// ProjectSpendOverlay retains only a project's tighter spend guardrail.
func ProjectSpendOverlay(request, global SessionLimits) SessionLimits {
	if !request.SpendCeilingEnabled || request.SessionSpendCeilingUSD <= 0 {
		return SessionLimits{}
	}
	overlay := SessionLimits{}
	for _, rule := range projectLimitRules {
		rule.apply(&overlay, request, global)
	}
	return overlay
}

// DeviceOnlyLimitFields returns, sorted, the settings patch fields a project
// overlay cannot hold.
func DeviceOnlyLimitFields(fields []string) []string {
	var deviceOnly []string
	for _, field := range fields {
		if !slices.ContainsFunc(projectLimitRules, func(rule projectLimitRule) bool {
			return slices.Contains(rule.fields, field)
		}) {
			deviceOnly = append(deviceOnly, field)
		}
	}
	slices.Sort(deviceOnly)
	return deviceOnly
}

// NormalizeSessionLimits fills numeric defaults except continuous budgets derived from true_window.
func NormalizeSessionLimits(lim SessionLimits) SessionLimits {
	def := DefaultSessionLimits()
	if lim.MaxIterations <= 0 {
		lim.MaxIterations = def.MaxIterations
	}
	if lim.MaxToolSpillBytes <= 0 {
		lim.MaxToolSpillBytes = def.MaxToolSpillBytes
	}
	if lim.SessionSpendCeilingUSD < 0 {
		lim.SessionSpendCeilingUSD = 0
	}
	if lim.SpendWarningRatio < 0.1 || lim.SpendWarningRatio > 0.95 {
		lim.SpendWarningRatio = def.SpendWarningRatio
	}
	if lim.SpendSoftStop == nil {
		lim.SpendSoftStop = def.SpendSoftStop
	}
	if lim.LLMTurnTimeoutSec <= 0 {
		lim.LLMTurnTimeoutSec = def.LLMTurnTimeoutSec
	}
	if lim.LLMStreamStallTimeoutSec <= 0 {
		lim.LLMStreamStallTimeoutSec = def.LLMStreamStallTimeoutSec
	}
	if lim.CoordinatorHostTurnTimeoutSec <= 0 {
		lim.CoordinatorHostTurnTimeoutSec = def.CoordinatorHostTurnTimeoutSec
	}
	if lim.CoordinatorMaxSleepSec <= 0 {
		lim.CoordinatorMaxSleepSec = def.CoordinatorMaxSleepSec
	}
	if lim.AwaitParentWorkersTimeoutSec <= 0 {
		lim.AwaitParentWorkersTimeoutSec = def.AwaitParentWorkersTimeoutSec
	}
	if lim.OverlayPromoteMaxIterations <= 0 {
		lim.OverlayPromoteMaxIterations = def.OverlayPromoteMaxIterations
	}
	return lim
}

// CoordinatorLoopEnabled returns whether host auto-Prompt is allowed.
func (l SessionLimits) CoordinatorLoopEnabled() bool {
	if l.CoordinatorLoop == nil {
		return true
	}
	return *l.CoordinatorLoop
}

// SpendSoftStopEnabled reports whether crossing a ceiling during a running
// coordinator turn receives one bounded tool-capable landing round.
func (l SessionLimits) SpendSoftStopEnabled() bool {
	if l.SpendSoftStop == nil {
		return true
	}
	return *l.SpendSoftStop
}

// LLMTurnTimeout returns the per-completion stream wall clock for one LLM turn.
func (l SessionLimits) LLMTurnTimeout() time.Duration {
	return sessionWallClockTimeout(l.LLMTurnTimeoutSec, DefaultSessionLimits().LLMTurnTimeoutSec)
}

// Stream stalls and the total turn deadline have separate limits.
func (l SessionLimits) LLMStreamStallTimeout() time.Duration {
	return sessionWallClockTimeout(l.LLMStreamStallTimeoutSec, DefaultSessionLimits().LLMStreamStallTimeoutSec)
}

// CoordinatorHostTurnTimeout returns the wall clock for one host-initiated coordinator prompt turn.
func (l SessionLimits) CoordinatorHostTurnTimeout() time.Duration {
	return sessionWallClockTimeout(l.CoordinatorHostTurnTimeoutSec, DefaultSessionLimits().CoordinatorHostTurnTimeoutSec)
}

// CoordinatorMaxSleep returns the maximum wait() sleep duration for the coordinator loop.
func (l SessionLimits) CoordinatorMaxSleep() time.Duration {
	return sessionWallClockTimeout(l.CoordinatorMaxSleepSec, DefaultSessionLimits().CoordinatorMaxSleepSec)
}

// AwaitParentWorkersTimeout returns how long to block waiting for parent-session workers.
func (l SessionLimits) AwaitParentWorkersTimeout() time.Duration {
	return sessionWallClockTimeout(l.AwaitParentWorkersTimeoutSec, DefaultSessionLimits().AwaitParentWorkersTimeoutSec)
}

func sessionWallClockTimeout(sec, defaultSec int) time.Duration {
	if sec <= 0 {
		sec = defaultSec
	}
	return time.Duration(sec) * time.Second
}

// ApplyDerivedSessionLimits applies derived continuous-budget ceilings without
// mutating stored preferences: zero uses the derived ceiling, and for
// MaxToolResultBytes any positive configured override is capped at the derived
// ceiling while smaller explicit overrides remain effective.
func ApplyDerivedSessionLimits(lim SessionLimits, derived llm.SessionLimitFields) SessionLimits {
	if lim.MaxToolResultBytes <= 0 || (derived.MaxToolResultBytes > 0 && lim.MaxToolResultBytes > derived.MaxToolResultBytes) {
		lim.MaxToolResultBytes = derived.MaxToolResultBytes
	}
	if lim.MaxCoordinatorLoopCycles <= 0 {
		lim.MaxCoordinatorLoopCycles = derived.MaxCoordinatorLoopCycles
	}
	return lim
}

// EffectiveMaxCoordinatorLoopCycles returns the per-run loop wake budget.
func (l SessionLimits) EffectiveMaxCoordinatorLoopCycles() int {
	if l.MaxCoordinatorLoopCycles <= 0 {
		return llm.ScaleLimitsFromTrueWindow(modelinfo.DefaultFallbackTrueWindow).MaxCoordinatorLoopCycles
	}
	return l.MaxCoordinatorLoopCycles
}

// SettingsFingerprint hashes session limit fields that invalidate compiled prompt cache.
func (l SessionLimits) SettingsFingerprint() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf(
		"iter=%d|tool=%d|timeout=%d|stall=%d|host=%d|sleep=%d|workers=%d",
		l.MaxIterations,
		l.MaxToolResultBytes,
		l.LLMTurnTimeoutSec,
		l.LLMStreamStallTimeoutSec,
		l.CoordinatorHostTurnTimeoutSec,
		l.CoordinatorMaxSleepSec,
		l.AwaitParentWorkersTimeoutSec,
	)))
	return hex.EncodeToString(sum[:8])
}
