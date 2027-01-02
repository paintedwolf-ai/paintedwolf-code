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
	Level             string             `json:"-"`
	SourceContext     *api.SourceContext `json:"-"`
	SummaryThroughOrd int64              `json:"-"`
	ThroughOrd        int64              `json:"-"`
	NextSummaryPageID uint64             `json:"-"`
	// The covered ordinals that no item stands for; zero means none.
	UnsummarizedFromOrd    int64                                 `json:"-"`
	UnsummarizedThroughOrd int64                                 `json:"-"`
	Facts                  []messageview.ContinuationSummaryItem `json:"facts"`
	Completed              []messageview.ContinuationSummaryItem `json:"completed"`
	Reacquire              []messageview.ContinuationSummaryItem `json:"reacquire"`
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
	allowed := make(map[string]compactionSummaryFieldSpec, len(compactionSummaryFields))
	for _, spec := range compactionSummaryFields {
		allowed[spec.name] = spec
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return compactionSummary{}, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return compactionSummary{}, fmt.Errorf("expected JSON object")
	}
	var raw rawCompactionSummary
	seen := make(map[string]bool, len(compactionSummaryFields))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return compactionSummary{}, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return compactionSummary{}, fmt.Errorf("expected string field name")
		}
		spec, ok := allowed[key]
		if !ok {
			return compactionSummary{}, fmt.Errorf("unknown field %q", key)
		}
		if seen[key] {
			return compactionSummary{}, fmt.Errorf("duplicate field %q", key)
		}
		seen[key] = true
		items, err := decodeStrictStringArray(dec, key)
		if err != nil {
			return compactionSummary{}, err
		}
		*spec.selectLines(&raw) = items
	}
	if tok, err := dec.Token(); err != nil {
		return compactionSummary{}, err
	} else if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return compactionSummary{}, fmt.Errorf("expected closing object delimiter")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return compactionSummary{}, err
	}
	for _, spec := range compactionSummaryFields {
		if !seen[spec.name] {
			return compactionSummary{}, fmt.Errorf("missing %s", spec.name)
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

func decodeStrictStringArray(dec *json.Decoder, field string) ([]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, fmt.Errorf("list fields must be arrays")
	}
	items := []string{}
	for dec.More() {
		itemTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if itemTok == nil {
			return nil, fmt.Errorf("%s entries must not be null", field)
		}
		s, ok := itemTok.(string)
		if !ok {
			return nil, fmt.Errorf("%s entries must be strings", field)
		}
		items = append(items, s)
	}
	if tok, err := dec.Token(); err != nil {
		return nil, err
	} else if delim, ok := tok.(json.Delim); !ok || delim != ']' {
		return nil, fmt.Errorf("expected closing array delimiter for %s", field)
	}
	return items, nil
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

// CompactedSource identifies a summarized or reduced row by its record address.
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

func (s CompactedSource) templateVars() map[string]any {
	vars := map[string]any{
		"handles":    append([]string(nil), s.Handles...),
		"tool":       s.Tool,
		"message_id": s.MessageID,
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
func renderContinuation(ctx context.Context, summary compactionSummary, sources []CompactedSource, omitted int) (string, error) {
	reach, occurrence := continuationOccurrence(ctx, summary, sources, omitted)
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
// from. A record written outside a request reaches nothing until one renders it.
func continuationOccurrence(ctx context.Context, summary compactionSummary, sources []CompactedSource, omitted int) (toolreach.Request, map[string]any) {
	rows := make([]map[string]any, 0, len(sources))
	for _, s := range sources {
		rows = append(rows, s.templateVars())
	}
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	return reach, map[string]any{
		"level":                    summary.Level,
		"summary_through_ord":      summary.SummaryThroughOrd,
		"through_ord":              summary.ThroughOrd,
		"unsummarized_from_ord":    summary.UnsummarizedFromOrd,
		"unsummarized_through_ord": summary.UnsummarizedThroughOrd,
		"facts":                    summaryItemTexts(summary.Facts),
		"completed":                summaryItemTexts(summary.Completed),
		"reacquire":                summaryItemTexts(summary.Reacquire),
		"compacted_sources":        rows,
		"sources_omitted":          omitted,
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
