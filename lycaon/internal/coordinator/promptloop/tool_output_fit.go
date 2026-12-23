package promptloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/pkg/api"
)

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

// maxProjectionShrink bounds how much shorter projection makes a result: an
// escaped control character is six bytes in JSON and one in the text shown.
// A text longer than this multiple of the limit is too long without projecting it.
const maxProjectionShrink = 6

func projectsWithin(msg api.Message, maxBytes int) bool {
	return len(msg.Content) <= maxProjectionShrink*maxBytes && toolWireProjectionBytes(msg) <= maxBytes
}

// toolRow is one tool result as it is stored and as the model reads it.
type toolRow struct {
	stored api.Message
	// raw holds the unredacted text the next secret decision reads, nil when
	// redaction changed nothing.
	raw *api.Message
	// tags leads the text with the row's evidence handles.
	tags string
	// content is the stored text after its tags.
	content string
	// pinned keeps the row's visibility when a notice code is added.
	pinned bool
	// handle returns observed, the text the evidence was recorded from.
	handle, observed string
}

func messageText(msg api.Message) string {
	if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Content) != "" {
		return msg.ToolResult.Content
	}
	return msg.Content
}

func withMessageText(msg api.Message, content string) api.Message {
	msg.Content = content
	if msg.ToolResult != nil {
		result := *msg.ToolResult
		result.Content = content
		msg.ToolResult = &result
	}
	return msg
}

func (r *toolRow) tagged(content string) string {
	if r.tags == "" {
		return content
	}
	return strings.TrimSpace(r.tags + strings.TrimSpace(content))
}

func (r *toolRow) write(content string) {
	r.content = content
	r.stored = withMessageText(r.stored, r.tagged(content))
}

// shown is the message the model reads next: the raw copy while a secret
// decision needs it, the stored row otherwise.
func (r *toolRow) shown() api.Message { return transientMessageFromStored(r.stored, r.raw) }

func (r *toolRow) within(maxBytes int) bool {
	return projectsWithin(r.stored, maxBytes) && (r.raw == nil || projectsWithin(r.shown(), maxBytes))
}

// showStored gives the model the stored text; raw arguments stay for the
// secret decision.
func (r *toolRow) showStored() {
	if r.raw == nil {
		return
	}
	raw := withMessageText(*r.raw, r.stored.Content)
	raw.HostSecretRedaction = r.stored.HostSecretRedaction
	r.raw = &raw
}

// withResultCode states code on the result the way composing it with that code would.
func withResultCode(msg api.Message, code policycode.Code, pinned bool) api.Message {
	if msg.ToolResult == nil || code.IsZero() || slices.Contains(msg.ToolResult.Codes, code.String()) {
		return msg
	}
	result := *msg.ToolResult
	if len(result.Codes) == 0 && !pinned {
		result.UiVisibility = code.UIVisibility()
	}
	result.Codes = append(slices.Clone(result.Codes), code.String())
	if !slices.ContainsFunc(result.Feedback, func(item api.ToolFeedback) bool { return item.Code == code.String() }) {
		result.Feedback = append(slices.Clone(result.Feedback), api.ToolFeedback{Code: code.String()})
	}
	msg.ToolResult = &result
	return msg
}

// rowFit is the outcome of fitting one row.
type rowFit struct {
	limit  agentpresence.OutputLimit
	reject *toolrejection.ToolReject
}

// shortenToolRow cuts a row that is over maxBytes until the real row fits: a
// survey keeps the beginning of its page, JSON stays valid, text is cut, and
// the whole output is retained and named in a notice. The row is unchanged
// when it returns a refusal.
func (l *toolBatch) shortenToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *toolRow, maxBytes, maxSpillBytes int) rowFit {
	body, around := row.content, func(text string) string { return text }
	if marked, ok := datamark.Split(row.content); ok {
		body, around = marked.Body, marked.With
	}
	shorten := rowShortener{row: row, around: around, maxBytes: maxBytes}
	if limit, ok := l.Tools.clampSurveyRow(ctx, body, shorten); ok {
		return rowFit{limit: limit}
	}
	hostDataDir := l.Tools.hostDataDir(sess)
	overlay := tooloutput.IsOverlayPromoteTool(out.toolName)
	retain := tooloutput.SpillToolOutput
	if overlay && hostDataDir != "" {
		retain = tooloutput.SpillWholeToolOutput
	}
	spill := retain(ctx, hostDataDir, tooloutput.Screened(body), maxSpillBytes)
	if !spill.RejectCode.IsZero() {
		data := spill.RejectData
		if spill.RejectCode == policycode.ToolOutputSpillCapExceeded {
			data = tooloutput.EnrichSpillCapReject(out.toolName, toolArgsForEnrich(row.stored, out.toolArgs), body, maxSpillBytes)
		}
		spillWireLog.Info("tool spill rejected at commit", "code", spill.RejectCode, "tool", out.toolName, "original_bytes", spill.OriginalBytes, "reason", data["reason"])
		return rowFit{reject: &toolrejection.ToolReject{Code: spill.RejectCode, Data: data}}
	}
	spillWireLog.Info("tool spill written", "tool", out.toolName, "original_bytes", spill.OriginalBytes, "spill_bytes", spill.SpillBytes, "spill_path", spill.SpillPath, "capped", spill.SpillCapped)

	view, unavailable := l.Tools.publishOutputViewForSpill(ctx, sess, out, overlay, spill)
	vars := spillHintVars(spill, view, unavailable)
	code := policycode.ToolOutputTruncated
	if overlay {
		addOverlayVars(vars, toolOutputField(body, "result_handle"))
		code = policycode.OverlayPromoteSpill
	} else if spill.SpillCapped {
		code = policycode.ToolOutputSpillCapped
		vars["cap"] = tooloutput.EffectiveMaxSpillFileBytes(maxSpillBytes)
	}
	if row.handle != "" {
		addEvidenceHandleVars(vars, row.handle)
		vars["evidence_handle_full"] = !spill.SpillCapped && l.Tools.handleHoldsAll(ctx, sessionID, row)
	}
	notices := l.Tools.outputNotices(ctx, code, vars)
	fitted := false
	if tooloutput.IsStructuredToolJSON(body) {
		fitted = shorten.json(structuredBodies(body, spill, view, overlay), code, notices)
	} else {
		fitted = shorten.text(body, code, notices)
	}
	if !fitted {
		data := tooloutput.TooLargeRejectData(spill.OriginalBytes, maxBytes, "projected_wire_exceeds_cap")
		if spill.SpillPath != "" {
			data["spill_path"] = spill.SpillPath
		}
		return rowFit{reject: &toolrejection.ToolReject{Code: policycode.ToolResultTooLarge, Data: data}}
	}
	return rowFit{limit: agentpresence.OutputLimit{Spilled: true}}
}

// hostDataDir is the session's project data folder, created on first use.
func (l *toolInvocations) hostDataDir(sess *api.Session) string {
	if sess == nil {
		return ""
	}
	dir := project.HostDataDir(l.Deps.DataDir, sess.ProjectID)
	if dir != "" {
		_, _ = project.EnsureHostDataDir(l.Deps.DataDir, sess.ProjectID)
	}
	return dir
}

// handleHoldsAll reports whether recalling the row's handle returns the whole output.
func (l *toolInvocations) handleHoldsAll(ctx context.Context, sessionID string, row *toolRow) bool {
	if sessionID == "" || l.Deps.ResolveEvidenceHandleFull == nil {
		return false
	}
	sum := sha256.Sum256([]byte(row.observed))
	return l.Deps.ResolveEvidenceHandleFull(ctx, sessionID, row.handle, hex.EncodeToString(sum[:]), int64(len(row.observed)))
}

// clampSurveyRow keeps the beginning of a survey page or read that fits with
// the notice about it.
func (l *toolInvocations) clampSurveyRow(ctx context.Context, body string, shorten rowShortener) (agentpresence.OutputLimit, bool) {
	code := policycode.ToolSurveyByteClamped
	for i := range l.outputNotices(ctx, code, nil) {
		notice := func(clamp surveyreceipt.SessionClamp) outputNotice { return l.outputNotices(ctx, code, clamp.Vars)[i] }
		clamp, ok := surveyreceipt.ClampSessionToolOutput(body, func(clamp surveyreceipt.SessionClamp) bool {
			return len(clamp.Output) <= maxProjectionShrink*shorten.maxBytes && shorten.fits(clamp.Output, code, notice(clamp))
		})
		if ok {
			shorten.write(clamp.Output, code, notice(clamp))
			return agentpresence.OutputLimit{KeptEntries: clamp.KeptEntries, KeptThroughLine: clamp.KeptThroughLine}, true
		}
	}
	return agentpresence.OutputLimit{}, false
}

// rowShortener tries shorter texts in one row. Every text is judged by the
// row's own projection, so nothing about its size is estimated.
type rowShortener struct {
	row      *toolRow
	around   func(text string) string
	maxBytes int
}

func (s rowShortener) candidate(text string, code policycode.Code, notice outputNotice) (string, api.Message) {
	content := notice.text
	if strings.TrimSpace(text) != "" {
		content = text + "\n\n" + notice.text
	}
	content = s.around(content)
	return content, withMessageText(withResultCode(s.row.stored, code, s.row.pinned), s.row.tagged(content))
}

func (s rowShortener) fits(text string, code policycode.Code, notice outputNotice) bool {
	_, msg := s.candidate(text, code, notice)
	return projectsWithin(msg, s.maxBytes)
}

func (s rowShortener) write(text string, code policycode.Code, notice outputNotice) {
	content, msg := s.candidate(text, code, notice)
	s.row.content, s.row.stored = content, msg
	s.row.showStored()
}

// json writes the longest valid view of the first body that fits, under the
// fullest notice that leaves room for one. Each body is read once.
func (s rowShortener) json(bodies []structuredBody, code policycode.Code, notices []outputNotice) bool {
	for _, body := range bodies {
		best, chosen := len(notices), ""
		offer := func(text string) bool {
			for i := range best {
				if notices[i].locatorInBody && !body.declaresLocator(text) {
					continue
				}
				if s.fits(text, code, notices[i]) {
					best, chosen = i, text
					break
				}
			}
			return best == 0
		}
		if text := body.render(); !offer(text) {
			tooloutput.ShortenWireJSON(text, offer)
		}
		if best < len(notices) {
			s.write(chosen, code, notices[best])
			return true
		}
	}
	return false
}

// text cuts opaque output to the room the fullest fitting notice leaves. The
// projection shows opaque text as it is, so one measurement gives that room.
func (s rowShortener) text(body string, code policycode.Code, notices []outputNotice) bool {
	for _, notice := range notices {
		if notice.locatorInBody {
			continue
		}
		const probe = "x"
		_, msg := s.candidate(probe, code, notice)
		if room := s.maxBytes - toolWireProjectionBytes(msg) + len(probe); room > 0 {
			if cut := cutText(body, room); s.fits(cut, code, notice) {
				s.write(cut, code, notice)
				return true
			}
		}
		if s.fits("", code, notice) {
			s.write("", code, notice)
			return true
		}
	}
	return false
}

// cutText keeps the beginning of text within maxBytes, marked as cut.
func cutText(text string, maxBytes int) string {
	const suffix = runeclamp.TruncatedSuffix
	if len(text) <= maxBytes {
		return text
	}
	text = strings.TrimSuffix(text, suffix)
	if maxBytes <= len(suffix) {
		return runeclamp.CutBytes(text, maxBytes)
	}
	return runeclamp.CutBytes(text, maxBytes-len(suffix)) + suffix
}

// cutRefusal fits the host's own refusal text. It gives up feedback details and
// the tags before the code, which is the last thing the model needs to see.
func cutRefusal(row *toolRow, code policycode.Code, maxBytes int) error {
	shorten := rowShortener{row: row, around: func(text string) string { return text }, maxBytes: maxBytes}
	notices := truncationIndicators(code)
	if shorten.text(row.content, code, notices) {
		return nil
	}
	row.tags = ""
	if row.stored.ToolResult != nil {
		result := *row.stored.ToolResult
		result.Feedback = slices.Clone(result.Feedback)
		for i := range result.Feedback {
			result.Feedback[i] = api.ToolFeedback{Code: result.Feedback[i].Code}
		}
		row.stored.ToolResult = &result
	}
	if shorten.text(row.content, code, notices) {
		return nil
	}
	return oversizedRowError(row.stored, maxBytes)
}

// oversizedRowError reports a row the model cannot be given. Every session
// limit leaves room for a refusal, so it means the host broke that rule.
func oversizedRowError(msg api.Message, maxBytes int) error {
	return fmt.Errorf("%s: projected wire size %d exceeds effective cap %d", policycode.ToolResultTooLarge, toolWireProjectionBytes(msg), maxBytes)
}

// evidenceTags renders the leading tags of handles with what each covered.
func evidenceTags(handles []string, coverage map[string]string) string {
	const text = "x"
	return strings.TrimSuffix(withTagCoverage(prependEvidenceHandles(text, handles), coverage), text)
}

func prependEvidenceHandles(content string, handles []string) string {
	for i := len(handles) - 1; i >= 0; i-- {
		if handle := strings.TrimSpace(handles[i]); handle != "" {
			content = guidance.PrependHandleTag(content, handle)
		}
	}
	return content
}
