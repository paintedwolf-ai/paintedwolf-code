package promptloop

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

type toolOutputFitMeta struct {
	toolCallID       string
	occurrenceKey    string
	sessionOutputDir string
	// kept is the file this result already has, if its tool keeps it.
	kept *outputviews.View
	// sources are where the result came from when it came from outside.
	sources []string
}

// toolWireDataHeaderBytes is the exact byte length of the "Data from tool:\n"
// prefix added by transcript.Project for model-facing MessageRoleTool payloads.
const toolWireDataHeaderBytes = len("Data from tool:\n")

// toolWireProjectionBytes measures the exact byte length of msg after
// transcript.Project (data header, command/source projection, and structured
// tool_feedback invocation metadata).
func toolWireProjectionBytes(msg api.Message) int {
	for _, projected := range transcript.Project([]api.Message{msg}) {
		if projected.Role == api.MessageRoleTool {
			return len(projected.Content)
		}
	}
	return len(msg.Content)
}

// toolWireProjectionOverhead measures the initial model-facing byte overhead
// added by transcript.Project (and commit-time evidence handle tagging when
// eligible) for a MessageRoleTool payload so the first pass of fitToolOutput
// reserves close to the final wire budget.
func toolWireProjectionOverhead(sess *api.Session, tc api.ToolCall, origin api.MessageOrigin, run toolInvocation, toolCtx tools.ToolContext) int {
	const content = "x"
	probe := api.Message{
		ID:              uuid.Nil.String(),
		Role:            api.MessageRoleTool,
		Origin:          origin,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         content,
		EvidenceHandles: deliveryHandles(run.captures.sourceDeliveries),
		ToolResult: &api.ToolResult{
			Tool:       tc.Name,
			ToolCallID: tc.ID,
			Content:    content,
			Invocation: receiptForMeasure(tc, run, toolCtx),
		},
	}
	tagForMeasure(sess, tc, run, &probe)
	return max(toolWireDataHeaderBytes, toolWireProjectionBytes(probe)-len(content))
}

// tagForMeasure writes the evidence tags the commit will write: one for each
// source the program delivered with what it covered, and one for the handle the
// commit mints, for which the longest expected handle stands in.
func tagForMeasure(sess *api.Session, tc api.ToolCall, run toolInvocation, msg *api.Message) {
	const unminted = "command#9999"
	if run.captures.commandProgram != nil {
		msg.EvidenceHandles = append(slices.Clone(msg.EvidenceHandles), unminted)
		tagProgramRow(msg)
		stateCoverage(msg, deliveryCoverage(run.captures.sourceDeliveries))
		return
	}
	if sess != nil && toolEvidenceEligible(run, tc.Name, tc.Args) {
		msg.Content = guidance.PrependHandleTag(msg.Content, unminted)
		msg.ToolResult.Content = msg.Content
		msg.EvidenceHandles = append(slices.Clone(msg.EvidenceHandles), unminted)
		stateCoverage(msg, deliveryCoverage(run.captures.sourceDeliveries))
	}
}

// receiptForMeasure holds the facts the settled receipt will show the model, so
// the fit measures the message that is later stored.
func receiptForMeasure(tc api.ToolCall, run toolInvocation, toolCtx tools.ToolContext) *api.InvocationReceipt {
	revision, digest := invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if src := run.captures.sourceRun; src != nil {
		revision, digest = src.SourceRevision, src.SourceRootDigest
	}
	status := api.InvocationStatusCompleted
	if run.facts.Resolution() == api.ToolResultOutcomeRejected {
		status = api.InvocationStatusRejected
	}
	return &api.InvocationReceipt{
		ID: uuid.Nil.String(), Tool: tc.Name, ToolCallID: tc.ID,
		Status: status, Invoked: true, Failure: run.failure,
		SourceRevision: revision, SourceRootDigest: digest,
		SourceVerdict: sourceVerdictOf(run.captures.sourceRun),
	}
}

type toolOutputFraming struct {
	frameSource     string
	wireHeaderBytes int
	// maxBytesOverride, when > 0, overrides the session MaxToolResultBytes limit
	// directly during iterative refitting against measured projected wire bytes.
	maxBytesOverride int
	meta             toolOutputFitMeta
}

// fitToolOutput is the one gate every tool result passes on its way to the
// model: a successful result past the spill cap that carries no truncation
// receipt is refused, and every other result is fitted to the session wire,
// whole, truncated with a receipt, or refused.
func (l *toolBatch) fitToolOutput(ctx context.Context, sess *api.Session, tool string, args map[string]any, content string, succeeded bool, framing toolOutputFraming) toolResultProjection {
	meta := framing.meta
	maxBytes, maxSpillBytes := l.toolResultLimits(ctx, sess)
	if framing.maxBytesOverride > 0 {
		maxBytes = framing.maxBytesOverride
	}
	if maxBytes > 0 {
		overhead := max(0, framing.wireHeaderBytes)
		if framing.frameSource != "" && strings.TrimSpace(content) != "" {
			alreadyFramed := datamark.Framed(content)
			if alreadyFramed && len(content)+overhead > maxBytes {
				// Truncating an already-framed payload would sever its closing delimiter;
				// unwrap only when the matching closing delimiter is present so we never
				// drop a prefix from an unclosed payload or strip an original trailing '\n'.
				if unwrapped, ok := datamark.Unwrap(content); ok {
					content = unwrapped
					alreadyFramed = false
				}
			}
			if !alreadyFramed {
				// Reserve worst-case provenance framing overhead (including the '\n'
				// inserted when body lacks a trailing newline) so the final model-visible
				// wire tool_result strictly fits within maxBytes.
				overhead += len(datamark.Frame(framing.frameSource, "x", time.Now().UTC())) - 1
			}
		}
		if overhead > 0 {
			if maxBytes <= overhead {
				return toolResultProjection{
					reject: &toolrejection.ToolReject{
						Code: policycode.ToolResultTooLarge,
						Data: map[string]any{
							"bytes":          len(content),
							"cap":            maxBytes,
							"frame_overhead": overhead,
							"reason":         "provenance_frame_exceeds_cap",
						},
					},
				}
			}
			maxBytes -= overhead
		}
	}
	if succeeded {
		if code, data := tooloutput.ClassifyEmitReject(tool, args, content, maxSpillBytes); !code.IsZero() {
			spillWireLog.Info("tool emit rejected", "code", code, "tool", tool, "bytes", data["bytes"], "cap", data["cap"])
			return toolResultProjection{reject: &toolrejection.ToolReject{Code: code, Data: data}}
		}
	}
	// Compact only after stamping evidence handles.
	storage := l.Projection.projectToolResultForStorage(ctx, content, args)
	return l.Tools.truncateToolResultForSessionWithMeta(ctx, tool, storage, content, maxBytes, maxSpillBytes, sess, meta)
}

// Measure the projected message including receipt and evidence framing.
func (l *toolBatch) fitToolOutputToProjectedWire(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	toolOrigin api.MessageOrigin,
	toolCtx tools.ToolContext,
	run *toolInvocation,
) (singleToolOutcome, bool) {
	kept := l.keepResult(ctx, sess, tc, toolCtx, run)
	frameSource := ""
	var sources []string
	if toolOrigin.IsExternallyAuthored() {
		frameSource = retrievalSourceLabel(tc.Name, run.captures.retrievedFrom)
		sources = []string{frameSource}
	}
	effectiveMaxBytes, _ := l.toolResultLimits(ctx, sess)
	if tooloutput.IsOverlayPromoteTool(tc.Name) {
		effectiveMaxBytes = tooloutput.OverlayToolResultMaxBytes(effectiveMaxBytes)
	}
	framing := toolOutputFraming{
		frameSource:     frameSource,
		wireHeaderBytes: toolWireProjectionOverhead(sess, tc, toolOrigin, *run, toolCtx),
		meta: toolOutputFitMeta{
			toolCallID:       tc.ID,
			occurrenceKey:    toolCtx.Invocation.ID,
			sessionOutputDir: toolCtx.Host.SessionOutputDir,
			kept:             kept,
			sources:          sources,
		},
	}
	probe := *l.Tools
	probe.Deps.VisualStore = visual.ProjectionStore(probe.Deps.VisualStore)
	probe.Deps.DesignateProjectCover = nil
	measureProjected := func(candidate toolInvocation) int {
		probeMsg := probe.composeToolResultMessage(ctx, sess, sessionID, tc, assistantMessageID, toolOrigin, &candidate)
		if probeMsg.ToolResult != nil {
			probeMsg.ToolResult.Invocation = receiptForMeasure(tc, candidate, toolCtx)
			tagForMeasure(sess, tc, candidate, &probeMsg)
		}
		return toolWireProjectionBytes(probeMsg)
	}
	projected := l.fitMeasuredToolOutput(ctx, sess, tc, run, framing, effectiveMaxBytes, measureProjected)
	if projected.reject != nil {
		*run = l.Tools.refuseOutputDelivery(ctx, sess, tc, toolCtx, *run, projected.reject.Code, projected.reject.Data)
	} else if run.facts.Resolution() != api.ToolResultOutcomeRejected {
		return singleToolOutcome{}, false
	}
	return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, *run), true
}

func (l *toolBatch) fitMeasuredToolOutput(
	ctx context.Context,
	sess *api.Session,
	tc api.ToolCall,
	run *toolInvocation,
	framing toolOutputFraming,
	effectiveMaxBytes int,
	measureProjected func(toolInvocation) int,
) toolResultProjection {
	rawContent, rawFacts := run.content, run.facts
	const maxRefits = 3
	for pass := 0; ; pass++ {
		projected := l.fitToolOutput(ctx, sess, tc.Name, tc.Args, rawContent, run.succeeded(), framing)
		if projected.reject != nil {
			return projected
		}
		run.content, run.outputBanner, run.spill = projected.content, projected.outputBanner, projected.spill
		run.facts = rawFacts.Merge(projected.facts)
		run.captures.sourceReads = agentpresence.WithinLimit(run.captures.sourceReads, projected.limit)
		if run.facts.Resolution() == api.ToolResultOutcomeRejected || effectiveMaxBytes <= 0 {
			return projected
		}
		actualWireBytes := measureProjected(*run)
		if actualWireBytes <= effectiveMaxBytes {
			return projected
		}
		if pass == maxRefits {
			projected.reject = &toolrejection.ToolReject{
				Code: policycode.ToolResultTooLarge,
				Data: tooloutput.TooLargeRejectData(actualWireBytes, effectiveMaxBytes, "projected_wire_exceeds_cap"),
			}
			return projected
		}
		excess := actualWireBytes - effectiveMaxBytes
		// The fitter already reserves the provenance frame.
		datamarkReserve := 0
		if framing.frameSource != "" && strings.TrimSpace(run.content) != "" && !datamark.Framed(run.content) {
			datamarkReserve = len(datamark.Frame(framing.frameSource, "x", time.Now().UTC())) - 1
		}
		measuredOverhead := actualWireBytes - len(run.content) - datamarkReserve
		framing.wireHeaderBytes = max(framing.wireHeaderBytes+excess, measuredOverhead)
	}
}

// enforceCommittedToolWireCap verifies a committed tool result still fits
// within the session's effective wire cap after post-fit handle enrichment.
// It never byte-cuts structured JSON, never drops all structured JSON while
// reporting completed, and never exits silently over-cap: if valid fitting
// cannot fit, it emits a bounded TOOL_RESULT_TOO_LARGE refusal (or propagates
// an explicit delivery error when even the minimal refusal exceeds the cap).
func (l *toolBatch) enforceCommittedToolWireCap(ctx context.Context, sess *api.Session, toolName string, stored *api.Message, outputBanner string) error {
	if l == nil || stored == nil {
		return nil
	}
	effectiveMaxBytes, _ := l.toolResultLimits(ctx, sess)
	if tooloutput.IsOverlayPromoteTool(toolName) {
		effectiveMaxBytes = tooloutput.OverlayToolResultMaxBytes(effectiveMaxBytes)
	}
	if effectiveMaxBytes <= 0 {
		return nil
	}
	for pass := 0; pass < 3; pass++ {
		actual := toolWireProjectionBytes(*stored)
		if actual <= effectiveMaxBytes {
			return nil
		}
		excess := actual - effectiveMaxBytes
		content := stored.Content
		if stored.ToolResult != nil && strings.TrimSpace(stored.ToolResult.Content) != "" {
			content = stored.ToolResult.Content
		}
		// Preserve leading host evidence handle tags intact.
		var prefix strings.Builder
		rest := content
		for {
			tag, after := hostmarker.SplitEvidenceHandleTag(rest)
			if tag == "" {
				break
			}
			prefix.WriteString(rest[:len(rest)-len(after)])
			rest = after
		}
		// Keep the host notice the fit appended; only the tool's own bytes are trimmed.
		body, banner := rest, ""
		if outputBanner != "" && strings.HasSuffix(rest, outputBanner) {
			body = strings.TrimSuffix(strings.TrimSuffix(rest, outputBanner), "\n\n")
			banner = rest[len(body):]
		}
		targetBody := len(body) - excess
		if targetBody <= 0 {
			break
		}
		var trimmedBody string
		if tooloutput.IsStructuredToolJSON(body) {
			// Never byte-cut or drop all structured JSON while reporting completed.
			fitted, ok := tooloutput.FitWireJSON(body, targetBody)
			if !ok || strings.TrimSpace(fitted) == "" {
				break
			}
			trimmedBody = fitted
		} else {
			const suffix = runeclamp.TruncatedSuffix
			base := strings.TrimSuffix(body, suffix)
			if targetBody <= len(suffix) {
				trimmedBody = runeclamp.CutBytes(base, targetBody)
			} else {
				trimmedBody = runeclamp.CutBytes(base, targetBody-len(suffix)) + suffix
			}
		}
		next := prefix.String() + trimmedBody + banner
		if trimmedBody == "" && strings.HasPrefix(banner, "\n\n") {
			next = prefix.String() + strings.TrimPrefix(banner, "\n\n")
		}
		if next == content {
			break
		}
		stored.Content = next
		if stored.ToolResult != nil {
			stored.ToolResult.Content = next
		}
	}
	if toolWireProjectionBytes(*stored) <= effectiveMaxBytes {
		return nil
	}
	// Fail closed: emit a bounded TOOL_RESULT_TOO_LARGE delivery refusal and
	// verify its final projected wire bytes fit; otherwise propagate an error.
	refusal := fitCompactTruncationIndicator(policycode.ToolResultTooLarge.String(), effectiveMaxBytes)
	stored.Content = refusal
	if stored.ToolResult != nil {
		stored.ToolResult.Outcome = api.ToolResultOutcomeRejected
		stored.ToolResult.Content = refusal
		if !slices.Contains(stored.ToolResult.Codes, policycode.ToolResultTooLarge.String()) {
			stored.ToolResult.Codes = append(stored.ToolResult.Codes, policycode.ToolResultTooLarge.String())
		}
	}
	if got := toolWireProjectionBytes(*stored); got > effectiveMaxBytes {
		overhead := got - len(refusal)
		if effectiveMaxBytes > overhead {
			bounded := fitCompactTruncationIndicator(policycode.ToolResultTooLarge.String(), effectiveMaxBytes-overhead)
			stored.Content = bounded
			if stored.ToolResult != nil {
				stored.ToolResult.Content = bounded
			}
		}
	}
	if finalBytes := toolWireProjectionBytes(*stored); finalBytes > effectiveMaxBytes {
		return fmt.Errorf("%s: projected wire size %d exceeds effective cap %d", policycode.ToolResultTooLarge, finalBytes, effectiveMaxBytes)
	}
	return nil
}

// enforceTransientToolWireCap ensures a secret-storage transient overlay never
// resurrects raw bytes for a delivery-rejected row and strictly fits the
// effective wire cap after handle enrichment, preserving durable redaction.
func (l *toolBatch) enforceTransientToolWireCap(
	ctx context.Context,
	sess *api.Session,
	toolName string,
	stored *api.Message,
	transient **api.Message,
	outputBanner string,
) error {
	if stored == nil || transient == nil || *transient == nil {
		return nil
	}
	if stored.ToolResult != nil && stored.ToolResult.Outcome == api.ToolResultOutcomeRejected {
		*transient = nil
		return nil
	}
	candidate := transientMessageFromStored(*stored, *transient)
	if err := l.enforceCommittedToolWireCap(ctx, sess, toolName, &candidate, outputBanner); err != nil {
		*transient = nil
		return err
	}
	if candidate.ToolResult != nil && candidate.ToolResult.Outcome == api.ToolResultOutcomeRejected {
		// Transient raw bytes could not fit within the wire cap; propagate the
		// bounded refusal (which carries no raw secret) to stored and drop transient.
		stored.Content = candidate.Content
		if stored.ToolResult != nil {
			stored.ToolResult.Outcome = candidate.ToolResult.Outcome
			stored.ToolResult.Content = candidate.ToolResult.Content
			stored.ToolResult.Codes = append([]string(nil), candidate.ToolResult.Codes...)
		}
		*transient = nil
		return nil
	}
	// Strip the prepended evidence handle prefix before updating *transient so
	// transientMessageFromStored re-prepends stored.EvidenceHandles cleanly once.
	stripHandles := func(s string) string {
		rest := s
		for {
			tag, after := hostmarker.SplitEvidenceHandleTag(rest)
			if tag == "" {
				break
			}
			rest = after
		}
		return rest
	}
	updated := **transient
	updated.Content = stripHandles(candidate.Content)
	if updated.ToolResult != nil && candidate.ToolResult != nil {
		clone := *updated.ToolResult
		clone.Content = stripHandles(candidate.ToolResult.Content)
		updated.ToolResult = &clone
	}
	*transient = &updated
	return nil
}
