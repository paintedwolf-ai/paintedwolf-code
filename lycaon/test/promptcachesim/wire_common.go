package promptcachesim

import (
	"fmt"
	"strings"
	"time"
)

// ParseOptions supplies optional test annotations when parsing wire requests.
type ParseOptions struct {
	// HasVolatileTail marks that the request ends with volatile per-request content
	// (Decision 001: top-level cache_control must not cover a volatile tail).
	HasVolatileTail bool
	// VolatileTrailingPositions marks the final N positions as volatile.
	VolatileTrailingPositions int
}

func assignCollapsedIndices(positions []WirePosition, collapseToolRuns bool) {
	for i := range positions {
		if i == 0 {
			positions[i].CollapsedIndex = 0
			continue
		}
		prev := positions[i-1]
		if collapseToolRuns &&
			positions[i].CollapsedKind != "" &&
			positions[i].CollapsedKind == prev.CollapsedKind &&
			positions[i].Section == prev.Section {
			positions[i].CollapsedIndex = prev.CollapsedIndex
			continue
		}
		positions[i].CollapsedIndex = prev.CollapsedIndex + 1
	}
}

func applyVolatileTail(parsed *ParsedRequest, opts ParseOptions) {
	n := opts.VolatileTrailingPositions
	if n <= 0 && opts.HasVolatileTail && len(parsed.Positions) > 0 {
		n = 1
	}
	for i := len(parsed.Positions) - n; i < len(parsed.Positions); i++ {
		if i >= 0 {
			parsed.Positions[i].Volatile = true
		}
	}
	// Decision 001 / I6: explicit checkpoints must not cover volatile tail
	// positions across any grammar (Claude, Bedrock, or marker-capable proxies).
	// Record non-blocking violations so bad baselines can still be measured while
	// acceptance checks reject marked tails.
	for _, m := range parsed.Markers {
		if m.PositionIndex >= 0 && m.PositionIndex < len(parsed.Positions) && parsed.Positions[m.PositionIndex].Volatile {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "marker_covers_volatile_tail",
				Message:  fmt.Sprintf("explicit cache marker at position %d covers volatile tail content (Decision 001)", m.PositionIndex),
				Position: m.PositionIndex,
				Blocking: false,
			})
		}
	}
}

func hasVolatileTail(parsed *ParsedRequest, opts ParseOptions) bool {
	if opts.HasVolatileTail || opts.VolatileTrailingPositions > 0 {
		return true
	}
	for _, p := range parsed.Positions {
		if p.Volatile {
			return true
		}
	}
	return false
}

func parseCacheTTLToken(token string) (time.Duration, error) {
	switch strings.TrimSpace(token) {
	case "5m":
		return 5 * time.Minute, nil
	case "1h":
		return time.Hour, nil
	default:
		return 0, fmt.Errorf("unknown ttl token %q", token)
	}
}

func validateSlotAndTTLOrder(parsed *ParsedRequest, profile ResolvedProfile, includeTopLevel bool) {
	totalSlots := len(parsed.Markers)
	if includeTopLevel && parsed.TopLevelMarker != nil {
		totalSlots++
	}
	if profile.MaxSlots > 0 && totalSlots > profile.MaxSlots {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "slot_limit_exceeded",
			Message:  fmt.Sprintf("request uses %d cache slots, exceeding limit %d", totalSlots, profile.MaxSlots),
			Position: -1,
			Blocking: true,
		})
	}
	if !profile.TTL.MonotonicDescending {
		return
	}
	var prev time.Duration
	for _, m := range parsed.Markers {
		if prev > 0 && m.TTL > prev {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "non_monotonic_ttl",
				Message:  fmt.Sprintf("shorter TTL %s precedes longer TTL %s", prev, m.TTL),
				Position: m.PositionIndex,
				Blocking: true,
			})
		}
		prev = m.TTL
	}
	if includeTopLevel && parsed.TopLevelMarker != nil && prev > 0 && parsed.TopLevelMarker.TTL > prev {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "non_monotonic_ttl",
			Message:  fmt.Sprintf("shorter TTL %s precedes top-level TTL %s", prev, parsed.TopLevelMarker.TTL),
			Position: -1,
			Blocking: true,
		})
	}
}
