package guidance

import (
	"context"
	"maps"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// PolicyFeedback is one frozen rule result. Its copy and machine facts travel together.
type PolicyFeedback struct {
	Anchor string `json:"anchor"`
	Rule   string `json:"rule"`
	Effect string `json:"effect"`
	Retain string `json:"retain,omitempty"`
	api.ToolFeedback
	Copy map[string]string `json:"-"`
}

func (f PolicyFeedback) Clone() PolicyFeedback {
	f.Details = jsonvalue.CloneMap(f.Details)
	f.Copy = maps.Clone(f.Copy)
	if f.Subject != nil {
		subject := *f.Subject
		f.Subject = &subject
	}
	return f
}

type emittedCopyFieldsKey struct{}

// WithEmittedCopyFields attaches the per-field hostsyntax.Encoded spans that
// were actually interpolated into pre-rendered OAR copy fields so
// RenderPolicyCopy can forward only the values emitted by reject/_reject.md
// when output observation is active.
func WithEmittedCopyFields(ctx context.Context, fields map[string][]pongoplain.EmittedValue) context.Context {
	if ctx == nil || len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, emittedCopyFieldsKey{}, fields)
}

func emittedCopyFieldsFromContext(ctx context.Context) map[string][]pongoplain.EmittedValue {
	if ctx == nil {
		return nil
	}
	fields, _ := ctx.Value(emittedCopyFieldsKey{}).(map[string][]pongoplain.EmittedValue)
	return fields
}

// RenderPolicyCopy formats the copy already evaluated at the occurrence.
// [OAR-COPY-1] Its templates are not re-evaluated against later host state.
func RenderPolicyCopy(ctx context.Context, code, effect string, copy map[string]string, details map[string]any) (string, error) {
	whatKey := "what"
	what, whatLead := trimSpaceOffset(copy["what"])
	if what == "" {
		whatKey = "title"
		what, whatLead = trimSpaceOffset(copy["title"])
	}
	if what == "" {
		whatKey = "cause"
		what, whatLead = trimSpaceOffset(copy["cause"])
	}
	if what == "" {
		whatKey = ""
		what, whatLead = code, 0
	}
	cause, causeLead := trimSpaceOffset(copy["cause"])
	why, whyLead := trimSpaceOffset(copy["why"])
	fix, fixLead := trimSpaceOffset(copy["fix"])
	instead, insteadLead := trimSpaceOffset(copy["instead"])

	var whatVal, causeVal, whyVal, fixVal, insteadVal any = what, cause, why, fix, instead
	if pongoplain.ObservingOutput(ctx) {
		if fields := emittedCopyFieldsFromContext(ctx); len(fields) > 0 {
			whatVal = composedField(what, whatLead, fields[whatKey])
			causeVal = composedField(cause, causeLead, fields["cause"])
			whyVal = composedField(why, whyLead, fields["why"])
			fixVal = composedField(fix, fixLead, fields["fix"])
			insteadVal = composedField(instead, insteadLead, fields["instead"])
		}
	}
	return RenderGuidance(ctx, "reject/_reject", map[string]any{
		"code": code, "effect": effect, "category": "", "what": whatVal,
		"execution": commandRecoveryView(details),
		"cause":     causeVal, "why": whyVal, "fix": fixVal, "instead": insteadVal,
	})
}

func trimSpaceOffset(raw string) (string, int) {
	leftTrimmed := strings.TrimLeftFunc(raw, unicode.IsSpace)
	return strings.TrimRightFunc(leftTrimmed, unicode.IsSpace), len(raw) - len(leftTrimmed)
}

func composedField(text string, lead int, spans []pongoplain.EmittedValue) any {
	if len(spans) == 0 {
		return text
	}
	shifted := make([]pongoplain.EmittedValue, 0, len(spans))
	for _, s := range spans {
		start := s.Start - lead
		end := s.End - lead
		if start < 0 || end <= start || end > len(text) {
			continue
		}
		shifted = append(shifted, pongoplain.EmittedValue{Start: start, End: end, Value: s.Value})
	}
	if len(shifted) == 0 {
		return text
	}
	return pongoplain.ComposedSpans(text, shifted...)
}

// resolveEmittedDataValues maps binding names actually interpolated into a
// copy field back to their sealed hostsyntax.Encoded values in data.
func resolveEmittedDataValues(bindings []string, data map[string]any) []hostsyntax.Encoded {
	if len(bindings) == 0 || len(data) == 0 {
		return nil
	}
	var out []hostsyntax.Encoded
	for _, name := range bindings {
		bare := strings.TrimPrefix(strings.TrimSpace(name), oarcopy.HostFactNamespace+".")
		raw, ok := data[name]
		if !ok && bare != name {
			raw, ok = data[bare]
		}
		if ok {
			out = appendEncodedValue(out, raw)
		}
		if bare == "next_steps" {
			if nextCalls, hasNext := data[api.ToolFeedbackNextCalls]; hasNext {
				out = appendEncodedValue(out, nextCalls)
			}
		}
	}
	return out
}

func appendEncodedValue(out []hostsyntax.Encoded, raw any) []hostsyntax.Encoded {
	switch typed := raw.(type) {
	case hostsyntax.Encoded:
		return append(out, typed)
	case []hostsyntax.Shell:
		for _, item := range typed {
			out = append(out, item)
		}
	case []toolreach.Call:
		for _, call := range typed {
			out = append(out, call.Text())
		}
	}
	return out
}
