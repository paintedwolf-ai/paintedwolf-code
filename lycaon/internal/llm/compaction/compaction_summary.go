package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonfence"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type compactionSummaryFormatKey struct{}

func WithSummaryFormat(ctx context.Context) context.Context {
	return context.WithValue(ctx, compactionSummaryFormatKey{}, true)
}

func SummaryFormatRequested(ctx context.Context) bool {
	v, _ := ctx.Value(compactionSummaryFormatKey{}).(bool)
	return v
}

type compactionSummary struct {
	Level             string                                `json:"-"`
	SourceContext     *api.SourceContext                    `json:"-"`
	SummaryThroughOrd int64                                 `json:"-"`
	ThroughOrd        int64                                 `json:"-"`
	NextSummaryPageID uint64                                `json:"-"`
	ReferenceOnly     bool                                  `json:"-"`
	Facts             []messageview.ContinuationSummaryItem `json:"facts"`
	Completed         []messageview.ContinuationSummaryItem `json:"completed"`
	Reacquire         []messageview.ContinuationSummaryItem `json:"reacquire"`
}

// parseCompactionSummary decodes one complete continuation record.
func parseCompactionSummary(raw string) (compactionSummary, error) {
	if out, ok := jsonfence.ParseStrict(raw, decodeCompactionSummary); ok {
		return out, nil
	}
	// Direct decoding preserves field-specific errors.
	_, err := strictDecodeCompactionSummary(strings.TrimSpace(raw))
	if err == nil {
		err = fmt.Errorf("content is not a single JSON object")
	}
	return compactionSummary{}, fmt.Errorf("parse compaction summary: %w", err)
}

func decodeCompactionSummary(candidate string) (compactionSummary, bool) {
	out, err := strictDecodeCompactionSummary(candidate)
	if err != nil {
		return compactionSummary{}, false
	}
	return out, true
}

type rawCompactionSummary struct {
	Facts     []string `json:"facts"`
	Completed []string `json:"completed"`
	Reacquire []string `json:"reacquire"`
}

type compactionSummaryFieldSpec struct {
	name          string
	minItems      int
	maxItems      int
	minItemLength int
	maxItemLength int
	selectLines   func(*rawCompactionSummary) *[]string
}

const (
	compactionSummaryItemMinChars = 1
	compactionSummaryItemMaxChars = 160
)

// compactionSummaryFields is the single contract owner driving both
// compactionSummarySchema and strictDecodeCompactionSummary.
// Bounds keep small local models from writing paragraph-sized items that
// exhaust the context before the closing brace. Only facts has a floor.
var compactionSummaryFields = []compactionSummaryFieldSpec{
	{
		name:          "facts",
		minItems:      1,
		maxItems:      8,
		minItemLength: compactionSummaryItemMinChars,
		maxItemLength: compactionSummaryItemMaxChars,
		selectLines:   func(r *rawCompactionSummary) *[]string { return &r.Facts },
	},
	{
		name:          "completed",
		minItems:      0,
		maxItems:      5,
		minItemLength: compactionSummaryItemMinChars,
		maxItemLength: compactionSummaryItemMaxChars,
		selectLines:   func(r *rawCompactionSummary) *[]string { return &r.Completed },
	},
	{
		name:          "reacquire",
		minItems:      0,
		maxItems:      8,
		minItemLength: compactionSummaryItemMinChars,
		maxItemLength: compactionSummaryItemMaxChars,
		selectLines:   func(r *rawCompactionSummary) *[]string { return &r.Reacquire },
	},
}

func strictDecodeCompactionSummary(trimmed string) (compactionSummary, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &fields); err != nil {
		return compactionSummary{}, err
	}
	for _, spec := range compactionSummaryFields {
		if _, ok := fields[spec.name]; !ok {
			return compactionSummary{}, fmt.Errorf("missing %s", spec.name)
		}
	}
	var raw rawCompactionSummary
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return compactionSummary{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return compactionSummary{}, err
	}
	for _, spec := range compactionSummaryFields {
		if *spec.selectLines(&raw) == nil {
			return compactionSummary{}, fmt.Errorf("list fields must be arrays")
		}
	}
	for _, spec := range compactionSummaryFields {
		linesPtr := spec.selectLines(&raw)
		// Drop blank bullets before enforcing item counts and lengths.
		lines := cleanSummaryLines(*linesPtr)
		if len(lines) < spec.minItems {
			if spec.minItems == 1 {
				return compactionSummary{}, fmt.Errorf("%s must contain at least one item", spec.name)
			}
			return compactionSummary{}, fmt.Errorf("%s must contain at least %d items", spec.name, spec.minItems)
		}
		if len(lines) > spec.maxItems {
			return compactionSummary{}, fmt.Errorf("%s exceeds %d items", spec.name, spec.maxItems)
		}
		for _, line := range lines {
			runeCount := len([]rune(line))
			if runeCount < spec.minItemLength {
				return compactionSummary{}, fmt.Errorf("%s item must be at least %d characters", spec.name, spec.minItemLength)
			}
			if runeCount > spec.maxItemLength {
				return compactionSummary{}, fmt.Errorf("%s item exceeds %d characters", spec.name, spec.maxItemLength)
			}
		}
		*linesPtr = lines
	}
	return compactionSummary{
		Facts:     summaryItemsFromStrings(raw.Facts, 0, 0),
		Completed: summaryItemsFromStrings(raw.Completed, 0, 0),
		Reacquire: summaryItemsFromStrings(raw.Reacquire, 0, 0),
	}, nil
}

func cleanSummaryLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func summaryItemsFromStrings(lines []string, startOrd, endOrd int64) []messageview.ContinuationSummaryItem {
	if len(lines) == 0 {
		return nil
	}
	items := make([]messageview.ContinuationSummaryItem, len(lines))
	for i, line := range lines {
		items[i] = messageview.ContinuationSummaryItem{Text: line, StartOrd: startOrd, EndOrd: endOrd}
	}
	return items
}

func summaryItemTexts(items []messageview.ContinuationSummaryItem) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Text
	}
	return out
}

func summaryItemTextsOrEmpty(items []messageview.ContinuationSummaryItem) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Text
	}
	return out
}

// CompactedSource identifies a summarized or reduced row for recall.
type CompactedSource struct {
	Handles      []string
	Tool         string
	MessageID    string
	Ord          int64
	Command      string
	Conclusion   string
	ExitCode     *int
	Verdict      string
	ProgramState string
	StopCode     string
}

func (s CompactedSource) hasDescription() bool {
	return s.Conclusion != "" || s.Command != "" || s.ExitCode != nil || s.Verdict != "" || s.ProgramState != "" || s.StopCode != ""
}

func (s CompactedSource) withoutDescription() CompactedSource {
	s.Command = ""
	s.Conclusion = ""
	s.ExitCode = nil
	s.Verdict = ""
	s.ProgramState = ""
	s.StopCode = ""
	return s
}

// TemplateVars names the source and the recall calls that recover it from
// history covered through throughOrd.
func (s CompactedSource) TemplateVars(throughOrd int64) map[string]any {
	handles := make([]map[string]any, len(s.Handles))
	for i, h := range s.Handles {
		handles[i] = map[string]any{"id": h, "recall_call": recallargs.HandleCall(h)}
	}
	vars := map[string]any{
		"handles":    handles,
		"tool":       s.Tool,
		"message_id": s.MessageID,
	}
	if s.MessageID != "" && throughOrd > 0 {
		vars["record_call"] = recallargs.HistoryCall(recallargs.HistoryRequest{ThroughOrd: throughOrd, MessageID: s.MessageID, Format: "record"})
	}
	if s.Conclusion != "" {
		vars["conclusion"] = strconv.Quote(s.Conclusion)
	}
	if s.Command != "" {
		vars["command"] = strconv.Quote(s.Command)
	}
	if s.ExitCode != nil {
		vars["exit_code"] = strconv.Itoa(*s.ExitCode)
	}
	if s.Verdict != "" {
		vars["verdict"] = s.Verdict
	}
	if s.ProgramState != "" {
		vars["program_state"] = s.ProgramState
	}
	if s.StopCode != "" {
		vars["stop_code"] = s.StopCode
	}
	return vars
}

// renderContinuation renders the selected facts and their recovery addresses.
func renderContinuation(ctx context.Context, summary compactionSummary, sources []CompactedSource, recallAvailable bool, omitted int) (string, error) {
	reach, occurrence := continuationOccurrence(ctx, summary, sources, recallAvailable, omitted)
	out, err := guidance.RenderGuidanceWithReach(ctx, reach, guidance.CompactionContinuationRecordRef, occurrence)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("continuation record %q rendered empty", guidance.CompactionContinuationRecordRef)
	}
	return out, nil
}

// continuationOccurrence is the reach and facts a continuation record renders
// from: recall stays out of reach unless the profile offers it and the
// recipient's reach is established.
func continuationOccurrence(ctx context.Context, summary compactionSummary, sources []CompactedSource, recallAvailable bool, omitted int) (toolreach.Request, map[string]any) {
	rows := make([]map[string]any, 0, len(sources))
	for _, s := range sources {
		rows = append(rows, s.TemplateVars(summary.ThroughOrd))
	}
	reach := toolreach.FromContext(ctx)
	reacquire := summary.Reacquire
	if !recallAvailable || !reach.Known() {
		reach = toolreach.Offered(nil)
		reacquire = nil
	}
	return reach, map[string]any{
		"level":               summary.Level,
		"summary_through_ord": summary.SummaryThroughOrd,
		"through_ord":         summary.ThroughOrd,
		"history_index_call":  recallargs.HistoryIndexCall(summary.ThroughOrd),
		"reference_only":      summary.ReferenceOnly,
		"facts":               summaryItemTexts(summary.Facts),
		"completed":           summaryItemTexts(summary.Completed),
		"reacquire":           summaryItemTexts(reacquire),
		"compacted_sources":   rows,
		"sources_omitted":     omitted,
	}
}

type summaryJSONSchema struct {
	Type                 string                            `json:"type"`
	AdditionalProperties bool                              `json:"additionalProperties"`
	Required             []string                          `json:"required"`
	Properties           map[string]summaryArrayJSONSchema `json:"properties"`
}

type summaryArrayJSONSchema struct {
	Type     string                      `json:"type"`
	MinItems int                         `json:"minItems,omitempty"`
	MaxItems int                         `json:"maxItems"`
	Items    summaryItemStringJSONSchema `json:"items"`
}

type summaryItemStringJSONSchema struct {
	Type      string `json:"type"`
	MinLength int    `json:"minLength"`
	MaxLength int    `json:"maxLength"`
}

func buildCompactionSummarySchema(specs []compactionSummaryFieldSpec) json.RawMessage {
	required := make([]string, 0, len(specs))
	properties := make(map[string]summaryArrayJSONSchema, len(specs))
	for _, spec := range specs {
		required = append(required, spec.name)
		properties[spec.name] = summaryArrayJSONSchema{
			Type:     "array",
			MinItems: spec.minItems,
			MaxItems: spec.maxItems,
			Items: summaryItemStringJSONSchema{
				Type:      "string",
				MinLength: spec.minItemLength,
				MaxLength: spec.maxItemLength,
			},
		}
	}
	raw, err := json.Marshal(summaryJSONSchema{
		Type:                 "object",
		AdditionalProperties: false,
		Required:             required,
		Properties:           properties,
	})
	if err != nil {
		panic(fmt.Sprintf("marshal compaction summary schema: %v", err))
	}
	return json.RawMessage(raw)
}

var compactionSummarySchema = buildCompactionSummarySchema(compactionSummaryFields)

// CompactionSummaryResponseFormat constrains durable continuation synthesis.
func CompactionSummaryResponseFormat() *modelcall.ResponseFormat {
	return modelcall.JSONSchemaFormat("compaction_summary", compactionSummarySchema)
}
