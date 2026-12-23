package guidance

import (
	"context"
	"maps"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/pkg/api"
)

// PolicyFeedback is one frozen rule result. Its copy and machine facts travel together.
type PolicyFeedback struct {
	Anchor string `json:"anchor"`
	Rule   string `json:"rule"`
	Effect string `json:"effect"`
	Retain string `json:"retain,omitempty"`
	api.ToolFeedback
	// PolicyCode is the decision's code; ToolFeedback.Code is its identifier.
	PolicyCode policycode.Code   `json:"-"`
	Copy       map[string]string `json:"-"`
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
type emittedCopyDynamicKey struct{}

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

// WithEmittedCopyDynamicSpans attaches the per-field dynamic interpolation byte
// spans produced when rendering authored policy YAML copy fields. Static bytes
// outside those spans remain authored policy copy; bytes inside them require a
// matching hostsyntax.Encoded span in WithEmittedCopyFields.
func WithEmittedCopyDynamicSpans(ctx context.Context, dynamic map[string][]pongoplain.ByteSpan) context.Context {
	if ctx == nil || len(dynamic) == 0 {
		return ctx
	}
	return context.WithValue(ctx, emittedCopyDynamicKey{}, dynamic)
}

func emittedCopyFieldsFromContext(ctx context.Context) map[string][]pongoplain.EmittedValue {
	if ctx == nil {
		return nil
	}
	fields, _ := ctx.Value(emittedCopyFieldsKey{}).(map[string][]pongoplain.EmittedValue)
	return fields
}

func emittedCopyDynamicFromContext(ctx context.Context) map[string][]pongoplain.ByteSpan {
	if ctx == nil {
		return nil
	}
	dynamic, _ := ctx.Value(emittedCopyDynamicKey{}).(map[string][]pongoplain.ByteSpan)
	return dynamic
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
		fields := emittedCopyFieldsFromContext(ctx)
		dynamic := emittedCopyDynamicFromContext(ctx)
		if len(fields) > 0 || len(dynamic) > 0 {
			whatVal = composedPolicyField(what, whatLead, fields[whatKey], dynamic, whatKey)
			causeVal = composedPolicyField(cause, causeLead, fields["cause"], dynamic, "cause")
			whyVal = composedPolicyField(why, whyLead, fields["why"], dynamic, "why")
			fixVal = composedPolicyField(fix, fixLead, fields["fix"], dynamic, "fix")
			insteadVal = composedPolicyField(instead, insteadLead, fields["instead"], dynamic, "instead")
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

func composedPolicyField(text string, lead int, spans []pongoplain.EmittedValue, dynamic map[string][]pongoplain.ByteSpan, key string) any {
	dyn, hasAuthoredDynamic := dynamic[key]
	if !hasAuthoredDynamic {
		return composedField(text, lead, spans)
	}
	return composedAuthoredField(text, lead, spans, dyn)
}

func composedAuthoredField(text string, lead int, spans []pongoplain.EmittedValue, dynamic []pongoplain.ByteSpan) any {
	shifted := shiftEmittedSpans(text, lead, spans)
	shiftedDyn := shiftByteSpans(text, lead, dynamic)
	return pongoplain.ComposedAuthoredCopy(text, shifted, shiftedDyn)
}

func composedField(text string, lead int, spans []pongoplain.EmittedValue) any {
	if len(spans) == 0 {
		return text
	}
	shifted := shiftEmittedSpans(text, lead, spans)
	if len(shifted) == 0 {
		return text
	}
	return pongoplain.ComposedSpans(text, shifted...)
}

func shiftEmittedSpans(text string, lead int, spans []pongoplain.EmittedValue) []pongoplain.EmittedValue {
	if len(spans) == 0 {
		return nil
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
	return shifted
}

func shiftByteSpans(text string, lead int, spans []pongoplain.ByteSpan) []pongoplain.ByteSpan {
	if len(spans) == 0 {
		return nil
	}
	shifted := make([]pongoplain.ByteSpan, 0, len(spans))
	for _, s := range spans {
		start := s.Start - lead
		end := s.End - lead
		if start < 0 || end <= start || end > len(text) {
			continue
		}
		shifted = append(shifted, pongoplain.ByteSpan{Start: start, End: end})
	}
	return shifted
}

func bindingDynamicSpans(bindings []oarcore.EmittedBinding) []pongoplain.ByteSpan {
	if len(bindings) == 0 {
		return nil
	}
	out := make([]pongoplain.ByteSpan, 0, len(bindings))
	for _, b := range bindings {
		if b.End > b.Start {
			out = append(out, pongoplain.ByteSpan{Start: b.Start, End: b.End})
		}
	}
	return out
}

// resolveEmittedDataValues maps interpolated copy bindings back to their
// sealed hostsyntax.Encoded values using only the exact byte spans produced by
// the formatter. When provenance is unavailable for a binding, none is invented.
func resolveEmittedDataValues(bindings []oarcore.EmittedBinding, data map[string]any) []pongoplain.EmittedValue {
	if len(bindings) == 0 || len(data) == 0 {
		return nil
	}
	var out []pongoplain.EmittedValue
	for _, b := range bindings {
		bare := strings.TrimPrefix(strings.TrimSpace(b.Name), oarcopy.HostFactNamespace+".")
		raw, ok := data[b.Name]
		if !ok && bare != b.Name {
			raw, ok = data[bare]
		}
		if !ok {
			continue
		}
		out = appendEncodedSpans(out, b, raw)
	}
	return out
}

func appendEncodedSpans(out []pongoplain.EmittedValue, b oarcore.EmittedBinding, raw any) []pongoplain.EmittedValue {
	switch typed := raw.(type) {
	case hostsyntax.Encoded:
		if b.End > b.Start {
			return append(out, pongoplain.EmittedValue{Start: b.Start, End: b.End, Value: typed})
		}
	case []hostsyntax.Shell:
		if len(b.Elements) != len(typed) {
			return out
		}
		for i, item := range typed {
			el := b.Elements[i]
			if el.End > el.Start {
				out = append(out, pongoplain.EmittedValue{Start: el.Start, End: el.End, Value: item})
			}
		}
	}
	return out
}
