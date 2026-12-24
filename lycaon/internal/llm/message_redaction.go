package llm

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

// fieldToolCalls is the wire path of a message's tool calls.
const fieldToolCalls = "tool_calls"

// fieldOrigin records provenance for a visited field.
type fieldOrigin struct {
	kind secretmatch.SourceKind
	tool string
}

// fieldScreen applies one decision to each visited field.
type fieldScreen interface {
	// text screens a field that is rewritten in place.
	text(origin fieldOrigin, field, label, value string) string
	// whole screens a field that can only be kept or dropped intact.
	whole(origin fieldOrigin, field string, values []string) bool
}

// requestPass is a field screen plus the per-message bookkeeping one pass needs.
type requestPass interface {
	fieldScreen
	// enter receives the source message before its fields are walked.
	enter(msg api.Message)
	// leave receives the copy the walk produced.
	leave(screened *api.Message)
}

// messageRedactor walks every screened field of a message or tool definition.
type messageRedactor struct {
	screen fieldScreen
	origin fieldOrigin
}

// Text screens one field and returns the copy that replaces it.
func (r *messageRedactor) Text(path, label, value string) string {
	return r.screen.text(r.origin, path, label, value)
}

// Whole screens a field that can only be kept or dropped intact.
func (r *messageRedactor) Whole(path string, values []string) bool {
	return r.screen.whole(r.origin, path, values)
}

// within walks a subtree whose fields answer to a different origin.
func (r *messageRedactor) within(origin fieldOrigin, walk func()) {
	prev := r.origin
	r.origin = origin
	walk()
	r.origin = prev
}

// redactionScreen rewrites each field and records a span per replacement.
type redactionScreen struct {
	ctx     context.Context
	matcher *secretmatch.Matcher
	keep    func(secretmatch.Match) bool
	written []writtenSpan
	// definitions records markers in tool definitions, which carry no message
	// metadata of their own.
	definitions secretReplacements
	// mark is the written count when the current message's walk began.
	mark int
}

// writtenSpan is one recorded replacement and the input range it covered.
type writtenSpan struct {
	span                   api.RedactedSpan
	sourceStart, sourceEnd int
	// wholeField means the field was dropped, not rewritten.
	wholeField bool
}

// keepOnlyReferences leaves every match except live managed values for the
// approval screen.
func keepOnlyReferences(secretmatch.Match) bool { return false }

func (s *redactionScreen) text(origin fieldOrigin, field, label, value string) string {
	out, replacements := s.matcher.ProjectLabeledWhere(s.ctx, label, value, s.keep)
	for _, replacement := range replacements {
		span := api.RedactedSpan{
			Field:     field,
			Start:     replacement.Start,
			Length:    replacement.Length,
			Kind:      api.RedactionKindSecret,
			Source:    api.RedactionSource(replacement.Source),
			RuleID:    replacement.RuleID,
			RuleTitle: replacement.Title,
		}
		if replacement.Reference != "" {
			span.Kind = api.RedactionKindManagedReference
		}
		if origin.kind == secretmatch.SourceToolDefinition {
			s.definitions.add(span.Kind)
		}
		s.written = append(s.written, writtenSpan{
			span: span, sourceStart: replacement.SourceStart, sourceEnd: replacement.SourceEnd,
		})
	}
	return out
}

func (s *redactionScreen) whole(_ fieldOrigin, field string, values []string) bool {
	matches := 0
	for _, value := range values {
		_, replacements := s.matcher.ProjectLabeledWhere(s.ctx, "", value, s.keep)
		matches += len(replacements)
	}
	if matches == 0 {
		return false
	}
	s.written = append(s.written, writtenSpan{
		span: api.RedactedSpan{
			Field:  field,
			Start:  0,
			Length: secretmatch.PlaceholderRunes(),
			Kind:   api.RedactionKindSecret,
			Source: api.RedactionSourceShapeRule,
		},
		wholeField: true,
	})
	return true
}

func (s *redactionScreen) enter(api.Message) { s.mark = len(s.written) }

// leave stamps a message with the markers its own fields produced. Earlier
// markers come from the screened copy, so no marker carries matched text.
func (s *redactionScreen) leave(screened *api.Message) {
	screened.HostSecretRedaction = api.NewHostSecretRedactionMeta(
		reconcileSpans(s.written[s.mark:], screened.HostSecretRedaction))
}

// redactMessageFields returns a screened copy and how many replacements it wrote.
func redactMessageFields(
	ctx context.Context,
	matcher *secretmatch.Matcher,
	msg api.Message,
	keep func(secretmatch.Match) bool,
) (api.Message, int) {
	screen := &redactionScreen{ctx: ctx, matcher: matcher, keep: keep}
	screen.enter(msg)
	out := (&messageRedactor{screen: screen}).message(msg)
	screen.leave(&out)
	return out, len(screen.written)
}

// message screens every string of one message and returns the copy. Tool
// calls are walked apart so their text answers to the call's provenance.
func (r *messageRedactor) message(msg api.Message) api.Message {
	body := msg
	body.ToolCalls = nil
	out := api.MapText(body, "", r)
	if msg.ToolCalls == nil {
		return out
	}
	out.ToolCalls = make([]api.ToolCall, len(msg.ToolCalls))
	for i, call := range msg.ToolCalls {
		r.within(fieldOrigin{kind: secretmatch.SourceToolCall, tool: call.Name}, func() {
			out.ToolCalls[i] = api.MapText(call, fieldToolCalls+"."+strconv.Itoa(i), r)
		})
	}
	return out
}

// reconcileSpans carries earlier markers into this copy. Each moves by the width
// change of fresh replacements before it in its field; one a fresh replacement
// covers, or in a dropped field, is superseded.
func reconcileSpans(fresh []writtenSpan, prior *api.HostSecretRedactionMeta) []api.RedactedSpan {
	spans := make([]api.RedactedSpan, 0, len(fresh)+prior.Occurrences())
	for _, written := range fresh {
		spans = append(spans, written.span)
	}
	for _, span := range prior.SpanList() {
		if moved, kept := carrySpan(span, fresh); kept {
			spans = append(spans, moved)
		}
	}
	return spans
}

func carrySpan(span api.RedactedSpan, fresh []writtenSpan) (api.RedactedSpan, bool) {
	shift := 0
	for _, written := range fresh {
		if written.span.Field != span.Field {
			continue
		}
		if written.wholeField {
			return span, false
		}
		if written.sourceStart < span.Start+span.Length && span.Start < written.sourceEnd {
			return span, false
		}
		if written.sourceEnd <= span.Start {
			shift += written.span.Length - (written.sourceEnd - written.sourceStart)
		}
	}
	span.Start += shift
	return span, true
}

// StorageTextRedactor applies the durable message policy to loose text in one
// pass. Its replacements keep the line breaks they cover, so line numbers hold.
func StorageTextRedactor(ctx context.Context, matcher *secretmatch.Matcher) func(string) string {
	if matcher == nil || matcher.Inert() {
		return func(text string) string { return text }
	}
	ctx = matcher.WithClassifications(ctx, matcher.ClassificationSnapshot(ctx))
	return func(text string) string {
		out, replacements := matcher.ProjectLabeledWhere(ctx, "", text, nil)
		return restoreLineBreaks(text, out, replacements)
	}
}

// StorageTextBlanker masks what StorageTextRedactor does, byte for byte: the
// text keeps its length and its line breaks.
func StorageTextBlanker(ctx context.Context, matcher *secretmatch.Matcher) func(string) string {
	if matcher == nil || matcher.Inert() {
		return func(text string) string { return text }
	}
	ctx = matcher.WithClassifications(ctx, matcher.ClassificationSnapshot(ctx))
	return func(text string) string {
		_, replacements := matcher.ProjectLabeledWhere(ctx, "", text, nil)
		if len(replacements) == 0 {
			return text
		}
		out := []byte(text)
		at, next := 0, 0
		for offset := range text {
			for next < len(replacements) && at >= replacements[next].SourceEnd {
				next++
			}
			if next == len(replacements) {
				break
			}
			if at >= replacements[next].SourceStart {
				_, size := utf8.DecodeRuneInString(text[offset:])
				secretmatch.BlankBytes(out[offset : offset+size])
			}
			at++
		}
		return string(out)
	}
}

// restoreLineBreaks follows each replacement with the line breaks it removed.
func restoreLineBreaks(source, screened string, replacements []secretmatch.Replacement) string {
	if len(replacements) == 0 {
		return screened
	}
	before, after := []rune(source), []rune(screened)
	var out strings.Builder
	cursor := 0
	for _, replacement := range replacements {
		end := replacement.Start + replacement.Length
		out.WriteString(string(after[cursor:end]))
		covered := string(before[replacement.SourceStart:replacement.SourceEnd])
		out.WriteString(strings.Repeat("\n", strings.Count(covered, "\n")))
		cursor = end
	}
	out.WriteString(string(after[cursor:]))
	return out.String()
}
