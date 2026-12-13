package promptcache

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// ObservedWireAttempt represents one physical HTTP attempt recorded by the
// fail-closed loopback fake endpoint (never trusting candidate telemetry alone).
type ObservedWireAttempt struct {
	// TransportID is an independent test-only correlation identity (such as a
	// per-connection or barrier-assigned handle) that never alters paid bytes.
	// Empty means attribution is ambiguous on byte-identical concurrent sends.
	TransportID  string
	Route        string
	ProducerKind modelcall.SessionProducerKind
	StepIndex    int
	BodyDigest   string
	InputTokens  int
	StatusCode   int
	IsRetry      bool
}

// ReconcileReport summarizes logical-call and retry reconciliation against an
// independent AllowanceManifest.
type ReconcileReport struct {
	LogicalCallsByProducer map[modelcall.SessionProducerKind]int
	RetriesByProducer      map[modelcall.SessionProducerKind][]int
	AmbiguousConcurrent    int
	Violations             []string
}

// ReconcileObservedAttempts reconciles physical HTTP attempts captured at the
// loopback server against an independent AllowanceManifest without conflating
// byte-identical concurrent logical calls as retries.
func ReconcileObservedAttempts(manifest AllowanceManifest, attempts []ObservedWireAttempt) ReconcileReport {
	report := ReconcileReport{
		LogicalCallsByProducer: make(map[modelcall.SessionProducerKind]int),
		RetriesByProducer:      make(map[modelcall.SessionProducerKind][]int),
	}
	allowByKind := make(map[modelcall.SessionProducerKind]ProducerOccurrenceAllowance, len(manifest.SendInventory))
	for _, item := range manifest.SendInventory {
		allowByKind[item.Kind] = item
	}

	// Track active logical calls keyed by independent TransportID.
	// Two byte-identical calls with distinct TransportIDs are NEVER merged as retries.
	seenTransport := make(map[string]ObservedWireAttempt)
	// Detect ambiguous concurrent identical sends lacking TransportID.
	unidentifiedByRouteDigest := make(map[string]int)

	for i, att := range attempts {
		allow, declared := allowByKind[att.ProducerKind]
		if !declared {
			report.Violations = append(report.Violations, fmt.Sprintf("attempt[%d]: undeclared producer %q", i, att.ProducerKind))
			continue
		}
		if att.InputTokens > allow.MaxInputTokensPerSend {
			report.Violations = append(report.Violations, fmt.Sprintf(
				"attempt[%d] (%s step %d): input tokens %d exceeds independent allowance %d (%s)",
				i, att.ProducerKind, att.StepIndex, att.InputTokens, allow.MaxInputTokensPerSend, allow.BudgetSource,
			))
		}
		if att.TransportID == "" {
			key := att.Route + "|" + att.BodyDigest
			unidentifiedByRouteDigest[key]++
			if unidentifiedByRouteDigest[key] > 1 {
				report.AmbiguousConcurrent++
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (%s step %d): ambiguous byte-identical concurrent send on route %q without independent transport identity (marked unknown; never counted as retry)",
					i, att.ProducerKind, att.StepIndex, att.Route,
				))
				continue
			}
			report.LogicalCallsByProducer[att.ProducerKind]++
			continue
		}

		if first, exists := seenTransport[att.TransportID]; exists {
			// Same TransportID => genuine retry of the same logical call.
			if first.BodyDigest != att.BodyDigest {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (%s transport %q): retry body digest changed (%s -> %s)",
					i, att.ProducerKind, att.TransportID, first.BodyDigest, att.BodyDigest,
				))
			}
			report.RetriesByProducer[att.ProducerKind] = append(report.RetriesByProducer[att.ProducerKind], att.StepIndex)
			if !slices.Contains(allow.AllowedRetrySteps, att.StepIndex) {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (%s): retry at step %d not in allowed_retry_steps %v",
					i, att.ProducerKind, att.StepIndex, allow.AllowedRetrySteps,
				))
			}
			continue
		}
		seenTransport[att.TransportID] = att
		report.LogicalCallsByProducer[att.ProducerKind]++
	}
	return report
}

// CheckCandidateResolverCap verifies that a candidate production budget cap
// never exceeds the independent YAML/residual allowance in manifest.
func CheckCandidateResolverCap(manifest AllowanceManifest, kind modelcall.SessionProducerKind, candidateCap int) error {
	for _, item := range manifest.SendInventory {
		if item.Kind == kind {
			if candidateCap > item.MaxInputTokensPerSend {
				return fmt.Errorf("candidate resolver cap %d for %s exceeds independent manifest allowance %d (%s)",
					candidateCap, kind, item.MaxInputTokensPerSend, item.BudgetSource)
			}
			return nil
		}
	}
	return fmt.Errorf("producer %s not found in manifest %s/%s", kind, manifest.WorkloadID, manifest.WindowCellID)
}
