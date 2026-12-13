package promptcache

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// ObservedWireAttempt represents one physical HTTP attempt recorded by the
// fail-closed loopback fake endpoint (never trusting candidate telemetry alone).
type ObservedWireAttempt struct {
	// TransportID is an independent test-only correlation identity that never
	// alters paid JSON bytes. Empty means attribution is ambiguous on
	// byte-identical concurrent sends.
	TransportID  string
	Route        string
	RouteID      string
	Model        string
	EndpointPath string
	ProducerKind modelcall.SessionProducerKind
	StepIndex    int
	BodyDigest   string
	InputTokens  int
	StatusCode   int
	IsRetry      bool
}

// ReconcileOptions controls strict count and route enforcement during
// reconciliation against an AllowanceManifest.
type ReconcileOptions struct {
	AllowedRoutes      []string
	AllowedRouteIDs    []string
	AllowedModels      []string
	EnforceExactCounts bool
	ObservedRefusals   map[modelcall.SessionProducerKind]int
}

// ReconcileReport summarizes logical-call and retry reconciliation against an
// independent AllowanceManifest.
type ReconcileReport struct {
	LogicalCallsByProducer map[modelcall.SessionProducerKind]int
	RetriesByProducer      map[modelcall.SessionProducerKind][]int
	StatusByTransport      map[string][]int
	StepsByTransport       map[string][]int
	AmbiguousConcurrent    int
	Violations             []string
}

type priorAttemptState struct {
	producer   modelcall.SessionProducerKind
	route      string
	routeID    string
	model      string
	stepIndex  int
	bodyDigest string
	lastStatus int
}

// ReconcileObservedAttempts reconciles physical HTTP attempts captured at the
// loopback server against an independent AllowanceManifest without conflating
// byte-identical concurrent logical calls as retries.
func ReconcileObservedAttempts(manifest AllowanceManifest, attempts []ObservedWireAttempt, opts ReconcileOptions) ReconcileReport {
	report := ReconcileReport{
		LogicalCallsByProducer: make(map[modelcall.SessionProducerKind]int),
		RetriesByProducer:      make(map[modelcall.SessionProducerKind][]int),
		StatusByTransport:      make(map[string][]int),
		StepsByTransport:       make(map[string][]int),
	}
	allowByKind := make(map[modelcall.SessionProducerKind]ProducerOccurrenceAllowance, len(manifest.SendInventory))
	allowedStepQuota := make(map[modelcall.SessionProducerKind]map[int]int, len(manifest.SendInventory))
	for _, item := range manifest.SendInventory {
		allowByKind[item.Kind] = item
		quotas := make(map[int]int, len(item.AllowedRetrySteps))
		for _, step := range item.AllowedRetrySteps {
			quotas[step]++
		}
		allowedStepQuota[item.Kind] = quotas
	}

	seenTransport := make(map[string]*priorAttemptState)
	retriesByProducerStep := make(map[modelcall.SessionProducerKind]map[int]int)
	unidentifiedByRouteDigest := make(map[string]int)

	for i, att := range attempts {
		if att.ProducerKind == "" {
			report.Violations = append(report.Violations, fmt.Sprintf("attempt[%d]: missing producer kind", i))
			continue
		}
		if len(opts.AllowedRoutes) > 0 && !slices.Contains(opts.AllowedRoutes, att.Route) {
			report.Violations = append(report.Violations, fmt.Sprintf("attempt[%d]: wrong route %q (allowed %v)", i, att.Route, opts.AllowedRoutes))
		}
		if len(opts.AllowedRouteIDs) > 0 && !slices.Contains(opts.AllowedRouteIDs, att.RouteID) {
			report.Violations = append(report.Violations, fmt.Sprintf("attempt[%d]: wrong route_id %q (allowed %v)", i, att.RouteID, opts.AllowedRouteIDs))
		}
		if len(opts.AllowedModels) > 0 && !slices.Contains(opts.AllowedModels, att.Model) {
			report.Violations = append(report.Violations, fmt.Sprintf("attempt[%d]: wrong model %q (allowed %v)", i, att.Model, opts.AllowedModels))
		}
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

		report.StatusByTransport[att.TransportID] = append(report.StatusByTransport[att.TransportID], att.StatusCode)
		report.StepsByTransport[att.TransportID] = append(report.StepsByTransport[att.TransportID], att.StepIndex)

		if prev, exists := seenTransport[att.TransportID]; exists {
			if prev.lastStatus >= 200 && prev.lastStatus < 300 {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (transport %q): retry after successful HTTP %d",
					i, att.TransportID, prev.lastStatus,
				))
			}
			if prev.producer != att.ProducerKind {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (transport %q): producer changed on retry (%s -> %s)",
					i, att.TransportID, prev.producer, att.ProducerKind,
				))
			}
			if prev.route != att.Route {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (transport %q): route changed on retry (%s -> %s)",
					i, att.TransportID, prev.route, att.Route,
				))
			}
			if prev.routeID != att.RouteID {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (transport %q): route_id changed on retry (%s -> %s)",
					i, att.TransportID, prev.routeID, att.RouteID,
				))
			}
			if prev.model != att.Model {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (transport %q): model changed on retry (%s -> %s)",
					i, att.TransportID, prev.model, att.Model,
				))
			}
			if prev.stepIndex != att.StepIndex {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (transport %q): step changed on retry (%d -> %d)",
					i, att.TransportID, prev.stepIndex, att.StepIndex,
				))
			}
			if prev.bodyDigest != att.BodyDigest {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (%s transport %q): retry body digest changed (%s -> %s)",
					i, att.ProducerKind, att.TransportID, prev.bodyDigest, att.BodyDigest,
				))
			}
			prev.lastStatus = att.StatusCode
			report.RetriesByProducer[att.ProducerKind] = append(report.RetriesByProducer[att.ProducerKind], att.StepIndex)
			if retriesByProducerStep[att.ProducerKind] == nil {
				retriesByProducerStep[att.ProducerKind] = make(map[int]int)
			}
			retriesByProducerStep[att.ProducerKind][att.StepIndex]++
			quota := allowedStepQuota[att.ProducerKind][att.StepIndex]
			if quota == 0 {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (%s): retry at step %d not in allowed_retry_steps %v",
					i, att.ProducerKind, att.StepIndex, allow.AllowedRetrySteps,
				))
			} else if retriesByProducerStep[att.ProducerKind][att.StepIndex] > quota {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"attempt[%d] (%s): duplicate retry at step %d (%d > allowed %d)",
					i, att.ProducerKind, att.StepIndex, retriesByProducerStep[att.ProducerKind][att.StepIndex], quota,
				))
			}
			continue
		}
		seenTransport[att.TransportID] = &priorAttemptState{
			producer:   att.ProducerKind,
			route:      att.Route,
			routeID:    att.RouteID,
			model:      att.Model,
			stepIndex:  att.StepIndex,
			bodyDigest: att.BodyDigest,
			lastStatus: att.StatusCode,
		}
		report.LogicalCallsByProducer[att.ProducerKind]++
	}

	if opts.EnforceExactCounts {
		for _, item := range manifest.SendInventory {
			gotSends := report.LogicalCallsByProducer[item.Kind]
			if gotSends < item.ExpectedSends {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"producer %s: missing logical sends (%d < expected %d)", item.Kind, gotSends, item.ExpectedSends,
				))
			} else if gotSends > item.ExpectedSends {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"producer %s: extra logical sends (%d > expected %d)", item.Kind, gotSends, item.ExpectedSends,
				))
			}
			gotRefusals := opts.ObservedRefusals[item.Kind]
			if gotRefusals != item.ExpectedPreSendRefusals {
				report.Violations = append(report.Violations, fmt.Sprintf(
					"producer %s: pre-send refusals %d != expected %d", item.Kind, gotRefusals, item.ExpectedPreSendRefusals,
				))
			}
		}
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
