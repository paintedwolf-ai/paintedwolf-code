package promptloop

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	rev, digest := invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if src := run.captures.sourceRun; src != nil {
		rev, digest = src.SourceRevision, src.SourceRootDigest
	}
	status := api.InvocationStatusCompleted
	if run.facts.Resolution() == api.ToolResultOutcomeRejected {
		status = api.InvocationStatusRejected
	}
	content := "x"
	var handles []string
	if run.captures.commandProgram != nil || (sess != nil && toolEvidenceEligible(run, tc.Name, tc.Args)) {
		const sampleHandle = "command#9999"
		content = guidance.PrependHandleTag(content, sampleHandle)
		handles = []string{sampleHandle}
	}
	probe := api.Message{
		ID:              uuid.Nil.String(),
		Role:            api.MessageRoleTool,
		Origin:          origin,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         content,
		EvidenceHandles: handles,
		ToolResult: &api.ToolResult{
			Tool:       tc.Name,
			ToolCallID: tc.ID,
			Content:    content,
			Invocation: &api.InvocationReceipt{
				ID:               uuid.Nil.String(),
				Tool:             tc.Name,
				ToolCallID:       tc.ID,
				Status:           status,
				Invoked:          true,
				SourceRevision:   rev,
				SourceRootDigest: digest,
			},
		},
	}
	return max(toolWireDataHeaderBytes, toolWireProjectionBytes(probe)-len("x"))
}

type toolOutputFraming struct {
	frameSource     string
	wireHeaderBytes int
	// maxBytesOverride, when > 0, overrides the session MaxToolResultBytes limit
	// directly during iterative refitting against measured projected wire bytes.
	maxBytesOverride int
}

// fitToolOutput is the one gate every tool result passes on its way to the
// model: a successful result past the spill cap that carries no truncation
// receipt is refused, and every other result is fitted to the session wire,
// whole, truncated with a receipt, or refused.
func (l *toolBatch) fitToolOutput(ctx context.Context, sess *api.Session, tool string, args map[string]any, content string, succeeded bool, framing toolOutputFraming) toolResultProjection {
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
				if unwrapped, ok := unwrapDatamarkFrame(content); ok {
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
						Code: tooloutput.ToolResultTooLargeCode,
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
		if code, data := tooloutput.ClassifyEmitReject(tool, args, content, maxSpillBytes); code != "" {
			spillWireLog.Info("tool emit rejected", "code", code, "tool", tool, "bytes", data["bytes"], "cap", data["cap"])
			return toolResultProjection{reject: &toolrejection.ToolReject{Code: code, Data: data}}
		}
	}
	// Compact only after stamping evidence handles.
	storage := l.Projection.projectToolResultForStorage(ctx, content, args)
	return l.Tools.truncateToolResultForSession(ctx, tool, storage, content, maxBytes, maxSpillBytes, sess)
}

// unwrapDatamarkFrame strips a well-formed datamark envelope only when its
// matching closing delimiter is present, preserving any original trailing '\n'.
func unwrapDatamarkFrame(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "⟪external:") {
		return text, false
	}
	closeOpen := strings.Index(trimmed, "⟫\n")
	if closeOpen < 0 {
		return text, false
	}
	nonce := trimmed[len("⟪external:"):closeOpen]
	if nonce == "" {
		return text, false
	}
	marker := datamark.UntrustedTeaching + "\n\n"
	bodyStart := strings.Index(trimmed, marker)
	if bodyStart < 0 {
		return text, false
	}
	closingTag := "⟪/external:" + nonce + "⟫"
	if !strings.HasSuffix(trimmed, "\n"+closingTag) {
		return text, false
	}
	// Strip only the closing delimiter tag so an original trailing newline is preserved.
	body := trimmed[bodyStart+len(marker) : len(trimmed)-len(closingTag)]
	return body, true
}

// fitToolOutputToProjectedWire fits run.content and verifies the ACTUAL composed,
// sidecar-applied, framed, and transcript.Project-rendered wire bytes fit within
// the effective tool result cap, iteratively tightening or failing closed.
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
	frameSource := ""
	if api.ExternallyAuthored(toolOrigin) {
		frameSource = retrievalSourceLabel(tc.Name, run.captures.retrievedFrom)
	}
	rawContent, rawFacts := run.content, run.facts
	effectiveMaxBytes, _ := l.toolResultLimits(ctx, sess)
	if tooloutput.IsOverlayPromoteTool(tc.Name) {
		effectiveMaxBytes = tooloutput.OverlayToolResultMaxBytes(effectiveMaxBytes)
	}
	framing := toolOutputFraming{
		frameSource:     frameSource,
		wireHeaderBytes: toolWireProjectionOverhead(sess, tc, toolOrigin, *run, toolCtx),
	}
	projected := l.fitToolOutput(ctx, sess, tc.Name, tc.Args, rawContent, run.succeeded(), framing)
	if projected.reject != nil {
		*run = l.Tools.refuseOutputDelivery(ctx, sess, tc, toolCtx, *run, projected.reject.Code, projected.reject.Data)
		return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, *run), true
	}
	run.content = projected.content
	run.facts = rawFacts.Merge(projected.facts)
	run.captures.sourceReads = agentpresence.WithinLimit(run.captures.sourceReads, projected.limit)
	if run.facts.Resolution() == api.ToolResultOutcomeRejected {
		return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, *run), true
	}
	if effectiveMaxBytes <= 0 {
		return singleToolOutcome{}, false
	}
	rev, digest := invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if src := run.captures.sourceRun; src != nil {
		rev, digest = src.SourceRevision, src.SourceRootDigest
	}
	measureProjected := func(candidate toolInvocation) int {
		probeMsg := l.Tools.composeToolResultMessage(ctx, sess, sessionID, tc, assistantMessageID, toolOrigin, &candidate)
		if probeMsg.ToolResult != nil {
			status := api.InvocationStatusCompleted
			if candidate.facts.Resolution() == api.ToolResultOutcomeRejected {
				status = api.InvocationStatusRejected
			}
			probeMsg.ToolResult.Invocation = &api.InvocationReceipt{
				ID:               uuid.Nil.String(),
				Tool:             tc.Name,
				ToolCallID:       tc.ID,
				Status:           status,
				Invoked:          true,
				SourceRevision:   rev,
				SourceRootDigest: digest,
			}
			// Account for the evidence handle tag prepended during commit enrichment
			// so the initial fit reserves exact handle + projection overhead cleanly.
			if candidate.captures.commandProgram != nil || (sess != nil && toolEvidenceEligible(candidate, tc.Name, tc.Args)) {
				sampleHandle := "command#9999"
				tagged := guidance.PrependHandleTag(probeMsg.Content, sampleHandle)
				probeMsg.Content = tagged
				probeMsg.ToolResult.Content = tagged
				probeMsg.EvidenceHandles = append(append([]string(nil), probeMsg.EvidenceHandles...), sampleHandle)
			}
		}
		return toolWireProjectionBytes(probeMsg)
	}
	for pass := 0; pass < 3; pass++ {
		actualWireBytes := measureProjected(*run)
		if actualWireBytes <= effectiveMaxBytes {
			return singleToolOutcome{}, false
		}
		excess := actualWireBytes - effectiveMaxBytes
		// Use the full measured projection overhead (minus any provenance frame
		// reserve that fitToolOutput already accounts for) so discrete-size
		// fitters such as FitWireJSON immediately target len(content) <= len(run.content)-excess
		// instead of creeping by excess bytes absorbed into fitter slack.
		datamarkReserve := 0
		if framing.frameSource != "" && strings.TrimSpace(run.content) != "" && !datamark.Framed(run.content) {
			datamarkReserve = len(datamark.Frame(framing.frameSource, "x", time.Now().UTC())) - 1
		}
		measuredOverhead := actualWireBytes - len(run.content) - datamarkReserve
		framing.wireHeaderBytes = max(framing.wireHeaderBytes+excess, measuredOverhead)
		refit := l.fitToolOutput(ctx, sess, tc.Name, tc.Args, rawContent, run.succeeded(), framing)
		if refit.reject != nil {
			*run = l.Tools.refuseOutputDelivery(ctx, sess, tc, toolCtx, *run, refit.reject.Code, refit.reject.Data)
			return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, *run), true
		}
		run.content = refit.content
		run.facts = rawFacts.Merge(refit.facts)
		run.captures.sourceReads = agentpresence.WithinLimit(run.captures.sourceReads, refit.limit)
	}
	if finalWireBytes := measureProjected(*run); finalWireBytes > effectiveMaxBytes {
		*run = l.Tools.refuseOutputDelivery(ctx, sess, tc, toolCtx, *run, tooloutput.ToolResultTooLargeCode, map[string]any{
			"bytes":  finalWireBytes,
			"cap":    effectiveMaxBytes,
			"reason": "projected_wire_exceeds_cap",
		})
		return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, *run), true
	}
	return singleToolOutcome{}, false
}

// enforceCommittedToolWireCap verifies a committed tool result still fits
// within the session's effective wire cap after post-fit handle enrichment.
// It never byte-cuts structured JSON, never drops all structured JSON while
// reporting completed, and never exits silently over-cap: if valid fitting
// cannot fit, it emits a bounded TOOL_RESULT_TOO_LARGE refusal (or propagates
// an explicit delivery error when even the minimal refusal exceeds the cap).
func (l *toolBatch) enforceCommittedToolWireCap(ctx context.Context, sess *api.Session, toolName string, stored *api.Message) error {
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
		// Preserve any trailing truncation/recall notice banner after "\n\n".
		body, banner := rest, ""
		if sep := strings.LastIndex(rest, "\n\n"); sep >= 0 && strings.Contains(rest[sep+2:], "Code: ") {
			body = rest[:sep]
			banner = rest[sep:]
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
	refusal := fitCompactTruncationIndicator(tooloutput.ToolResultTooLargeCode, effectiveMaxBytes)
	stored.Content = refusal
	if stored.ToolResult != nil {
		stored.ToolResult.Outcome = api.ToolResultOutcomeRejected
		stored.ToolResult.Content = refusal
		if !strings.Contains(strings.Join(stored.ToolResult.Codes, ","), tooloutput.ToolResultTooLargeCode) {
			stored.ToolResult.Codes = append(stored.ToolResult.Codes, tooloutput.ToolResultTooLargeCode)
		}
	}
	if got := toolWireProjectionBytes(*stored); got > effectiveMaxBytes {
		overhead := got - len(refusal)
		if effectiveMaxBytes > overhead {
			bounded := fitCompactTruncationIndicator(tooloutput.ToolResultTooLargeCode, effectiveMaxBytes-overhead)
			stored.Content = bounded
			if stored.ToolResult != nil {
				stored.ToolResult.Content = bounded
			}
		}
	}
	if finalBytes := toolWireProjectionBytes(*stored); finalBytes > effectiveMaxBytes {
		return fmt.Errorf("%s: projected wire size %d exceeds effective cap %d", tooloutput.ToolResultTooLargeCode, finalBytes, effectiveMaxBytes)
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
) error {
	if stored == nil || transient == nil || *transient == nil {
		return nil
	}
	if stored.ToolResult != nil && stored.ToolResult.Outcome == api.ToolResultOutcomeRejected {
		*transient = nil
		return nil
	}
	candidate := transientMessageFromStored(*stored, *transient)
	if err := l.enforceCommittedToolWireCap(ctx, sess, toolName, &candidate); err != nil {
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
