package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
)

// minSummarySliceRunes is the minimum non-empty payload slice (1 token) required
// to admit a part onto a summary page.
const minSummarySliceRunes = tokenest.DefaultDivisor

type CompactionInput struct {
	Text     string
	Messages []api.Message
	Consumed int
}

type summarySourceRow struct {
	msg          ContextMessage
	origin       string
	authority    string
	trustTier    string
	headerTool   string
	headerCallID string
	payload      string
	runes        []rune
}

type summaryPageCursor struct {
	rowIndex   int
	runeOffset int
	partNumber int
}

type summaryPagePart struct {
	RowIndex        int
	MessageID       string
	Ord             int64
	Part            int
	More            bool
	Role            string
	Origin          string
	Authority       string
	TrustTier       string
	Strategy        string
	SecretRedaction bool
	SecretReference bool
	ResultTool      string
	ResultCallID    string
	EvidenceHandles []string
	OmittedHandles  int
	HandlesText     string
	Payload         string
}

type compactionPage struct {
	Text       string
	Messages   []api.Message
	Parts      []summaryPagePart
	NextCursor summaryPageCursor
}

// BuildCompactionInput fits one summary page and its source provenance together.
func BuildCompactionInput(
	ctx context.Context,
	info SessionInfo,
	sliced []ContextMessage,
	maxTokens int,
	maxMessageTokens int,
) (CompactionInput, error) {
	rows, err := prepareSummaryRows(sliced)
	if err != nil {
		return CompactionInput{}, err
	}
	page, err := buildCompactionPage(ctx, info, rows, summaryPageCursor{partNumber: 1}, maxTokens, maxMessageTokens)
	if err != nil {
		return CompactionInput{}, err
	}
	return CompactionInput{Text: page.Text, Messages: page.Messages, Consumed: len(page.Parts)}, nil
}

func prepareSummaryRows(sliced []ContextMessage) ([]summarySourceRow, error) {
	rows := make([]summarySourceRow, 0, len(sliced))
	for _, msg := range sliced {
		row, err := newSummarySourceRow(msg)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func newSummarySourceRow(msg ContextMessage) (summarySourceRow, error) {
	_, origin, authority, trustTier := projectCompactionMessage(msg)
	headerTool, _ := sanitizeHeaderField(msg.ToolName, maxHeaderIdentRunes)
	headerCallID, _ := sanitizeHeaderField(msg.ToolCallID, maxHeaderIdentRunes)
	payload, err := sourcePayload(msg)
	if err != nil {
		return summarySourceRow{}, err
	}
	return summarySourceRow{
		msg:          msg,
		origin:       origin,
		authority:    authority,
		trustTier:    trustTier,
		headerTool:   headerTool,
		headerCallID: headerCallID,
		payload:      payload,
		runes:        []rune(payload),
	}, nil
}

func buildCompactionPage(
	ctx context.Context,
	info SessionInfo,
	rows []summarySourceRow,
	cursor summaryPageCursor,
	maxTokens int,
	maxMessageTokens int,
) (compactionPage, error) {
	if maxTokens <= 0 || maxMessageTokens <= 0 {
		return compactionPage{}, fmt.Errorf("compaction resume prompt requires positive token budgets")
	}
	if cursor.partNumber <= 0 {
		cursor.partNumber = 1
	}
	info.PriorContinuation = synthesisContext(info.PriorContinuation, maxTokens/4)
	baseText, err := renderCompactionUserPrompt(ctx, info, nil)
	if err != nil {
		return compactionPage{}, err
	}
	maxRunes := maxTokens * tokenest.DefaultDivisor
	baseRunes := utf8.RuneCountInString(baseText)
	if baseRunes > maxRunes {
		return compactionPage{}, fmt.Errorf("compaction resume prompt fixed envelope exceeds %d tokens", maxTokens)
	}
	if cursor.rowIndex >= len(rows) {
		return compactionPage{Text: baseText, NextCursor: cursor}, nil
	}

	maxMessageRunes := maxMessageTokens * tokenest.DefaultDivisor
	usedRunes := baseRunes
	cur := cursor
	var parts []summaryPagePart
	var prevCursors []summaryPageCursor
	for cur.rowIndex < len(rows) {
		part, nextCur, partRunes, ok, err := nextSummaryPagePart(
			ctx, info, baseRunes, rows[cur.rowIndex], cur, maxRunes, usedRunes, maxMessageRunes,
		)
		if err != nil {
			return compactionPage{}, err
		}
		if !ok {
			break
		}
		prevCursors = append(prevCursors, cur)
		parts = append(parts, part)
		usedRunes += partRunes
		cur = nextCur
	}
	if len(parts) == 0 {
		return compactionPage{}, fmt.Errorf("compaction resume prompt fixed envelope exceeds %d tokens", maxTokens)
	}
	return fitRenderedCompactionPage(ctx, info, rows, parts, prevCursors, cur, maxTokens, maxRunes)
}

func measurePartOverhead(ctx context.Context, info SessionInfo, baseRunes int, part summaryPagePart) (int, error) {
	probe := part
	probe.Payload = ""
	rendered, err := renderCompactionUserPrompt(ctx, info, summaryPartTemplateRows([]summaryPagePart{probe}))
	if err != nil {
		return 0, err
	}
	return utf8.RuneCountInString(rendered) - baseRunes, nil
}

func buildPartCandidate(
	ctx context.Context,
	info SessionInfo,
	baseRunes int,
	row summarySourceRow,
	cur summaryPageCursor,
	more bool,
	maxRunes int,
	usedRunes int,
	maxMessageRunes int,
) (summaryPagePart, int, int, error) {
	part := summaryPagePart{
		RowIndex:        cur.rowIndex,
		MessageID:       row.msg.ID,
		Ord:             row.msg.Ord,
		Part:            cur.partNumber,
		More:            more,
		Role:            row.msg.Role,
		Origin:          row.origin,
		Authority:       row.authority,
		TrustTier:       row.trustTier,
		Strategy:        compactionStrategy(row.msg),
		SecretRedaction: row.msg.HostSecretRedaction.Redactions() > 0,
		SecretReference: row.msg.HostSecretRedaction.References() > 0,
		ResultTool:      row.headerTool,
		ResultCallID:    row.headerCallID,
	}
	overhead, err := measurePartOverhead(ctx, info, baseRunes, part)
	if err != nil {
		return summaryPagePart{}, 0, 0, err
	}
	spaceLeft := maxRunes - usedRunes - overhead
	if len(row.msg.EvidenceHandles) > 0 {
		keyProbe := part
		keyProbe.HandlesText = "x"
		withKey, err := measurePartOverhead(ctx, info, baseRunes, keyProbe)
		if err != nil {
			return summaryPagePart{}, 0, 0, err
		}
		handleKeyRunes := withKey - overhead - 1
		reservePayload := min(minSummarySliceRunes, len(row.runes)-cur.runeOffset)
		availableForHandles := spaceLeft - reservePayload - handleKeyRunes
		if availableForHandles > 0 {
			partWidth := min(maxMessageRunes, spaceLeft-handleKeyRunes)
			handleBudget := min(partWidth/2, availableForHandles)
			handlesText, kept, omitted := formatEvidenceHandles(row.msg.EvidenceHandles, handleBudget)
			if handlesText != "" {
				part.HandlesText = handlesText
				part.EvidenceHandles = kept
				part.OmittedHandles = omitted
				overhead += handleKeyRunes + utf8.RuneCountInString(handlesText)
				spaceLeft = maxRunes - usedRunes - overhead
			} else {
				part.OmittedHandles = omitted
			}
		} else {
			part.OmittedHandles = len(row.msg.EvidenceHandles)
		}
	}
	return part, overhead, spaceLeft, nil
}

func nextSummaryPagePart(
	ctx context.Context,
	info SessionInfo,
	baseRunes int,
	row summarySourceRow,
	cur summaryPageCursor,
	maxRunes int,
	usedRunes int,
	maxMessageRunes int,
) (summaryPagePart, summaryPageCursor, int, bool, error) {
	remainingPayload := len(row.runes) - cur.runeOffset
	if remainingPayload <= maxMessageRunes {
		part, overhead, spaceLeft, err := buildPartCandidate(
			ctx, info, baseRunes, row, cur, false, maxRunes, usedRunes, maxMessageRunes,
		)
		if err != nil {
			return summaryPagePart{}, cur, 0, false, err
		}
		if spaceLeft >= remainingPayload {
			part.Payload = string(row.runes[cur.runeOffset:])
			nextCur := summaryPageCursor{rowIndex: cur.rowIndex + 1, runeOffset: 0, partNumber: 1}
			return part, nextCur, overhead + remainingPayload, true, nil
		}
		if remainingPayload == 0 {
			return summaryPagePart{}, cur, 0, false, nil
		}
	}

	part, overhead, spaceLeft, err := buildPartCandidate(
		ctx, info, baseRunes, row, cur, true, maxRunes, usedRunes, maxMessageRunes,
	)
	if err != nil {
		return summaryPagePart{}, cur, 0, false, err
	}
	if spaceLeft < minSummarySliceRunes {
		return summaryPagePart{}, cur, 0, false, nil
	}
	take := min(remainingPayload-1, min(maxMessageRunes, spaceLeft))
	if take <= 0 {
		return summaryPagePart{}, cur, 0, false, nil
	}
	part.Payload = string(row.runes[cur.runeOffset : cur.runeOffset+take])
	nextCur := summaryPageCursor{rowIndex: cur.rowIndex, runeOffset: cur.runeOffset + take, partNumber: cur.partNumber + 1}
	return part, nextCur, overhead + take, true, nil
}

func fitRenderedCompactionPage(
	ctx context.Context,
	info SessionInfo,
	rows []summarySourceRow,
	parts []summaryPagePart,
	prevCursors []summaryPageCursor,
	cur summaryPageCursor,
	maxTokens int,
	maxRunes int,
) (compactionPage, error) {
	for {
		text, err := renderCompactionUserPrompt(ctx, info, summaryPartTemplateRows(parts))
		if err != nil {
			return compactionPage{}, err
		}
		if tokenest.EstimateDefault(text) <= maxTokens {
			messages := make([]api.Message, len(parts))
			for i, part := range parts {
				messages[i] = api.Message{Content: part.Payload, SourceContext: rows[part.RowIndex].msg.SourceContext}
			}
			return compactionPage{Text: text, Messages: messages, Parts: parts, NextCursor: cur}, nil
		}
		if len(parts) > 1 {
			cur = prevCursors[len(parts)-1]
			parts = parts[:len(parts)-1]
			prevCursors = prevCursors[:len(prevCursors)-1]
			continue
		}
		excess := utf8.RuneCountInString(text) - maxRunes
		row := rows[parts[0].RowIndex]
		start := prevCursors[0].runeOffset
		remaining := len(row.runes) - start
		take := utf8.RuneCountInString(parts[0].Payload) - excess
		minNeeded := min(minSummarySliceRunes, remaining)
		if take < minNeeded || (remaining > 0 && take <= 0) {
			return compactionPage{}, fmt.Errorf("compaction resume prompt fixed envelope exceeds %d tokens", maxTokens)
		}
		parts[0].Payload = string(row.runes[start : start+take])
		parts[0].More = start+take < len(row.runes)
		cur = prevCursors[0]
		if parts[0].More {
			cur.runeOffset = start + take
			cur.partNumber++
		} else {
			cur.rowIndex++
			cur.runeOffset = 0
			cur.partNumber = 1
		}
	}
}

func renderCompactionUserPrompt(ctx context.Context, info SessionInfo, rows []map[string]any) (string, error) {
	prior := "No accepted clues supplied."
	if info.PriorContinuation != nil {
		raw, err := json.Marshal(info.PriorContinuation.Summary)
		if err != nil {
			return "", err
		}
		prior = string(raw)
	}
	current := ""
	if info.CurrentRequest != nil {
		rows := ContextMessagesFromAPI([]api.Message{*info.CurrentRequest})
		content, _, _, _ := projectCompactionMessage(rows[0])
		current = content
	}
	data := map[string]any{
		"current_request":    current,
		"prior_continuation": prior,
		"recent_messages":    rows,
	}
	return prompts.RenderUtilityPrompt(ctx, "compaction/resume-user", data)
}

func compactionStrategy(msg ContextMessage) string {
	if msg.CompactedChunk == nil {
		return ""
	}
	return msg.CompactedChunk.Strategy
}

func projectCompactionMessage(msg ContextMessage) (string, string, string, string) {
	canonical := api.NormalizeMessageProvenance(ContextMessageToAPI(msg))
	if len(canonical.ContentParts) == 0 {
		content := transcript.ProjectContentParts(canonical.Role, api.MessageTextParts(canonical))
		return content, string(canonical.Origin), string(canonical.Authority), string(canonical.TrustTier)
	}

	origin := string(canonical.ContentParts[0].Origin)
	authority := string(canonical.ContentParts[0].Authority)
	trustTier := string(canonical.ContentParts[0].TrustTier)
	for _, part := range canonical.ContentParts[1:] {
		if string(part.Origin) != origin {
			origin = "mixed"
		}
		if string(part.Authority) != authority {
			authority = "mixed"
		}
		if string(part.TrustTier) != trustTier {
			trustTier = "mixed"
		}
	}
	return transcript.ProjectContentParts(canonical.Role, canonical.ContentParts), origin, authority, trustTier
}
