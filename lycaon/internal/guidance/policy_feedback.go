package guidance

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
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

// WithEmittedCopyFields attaches the per-field hostsyntax.Encoded values that
// were actually interpolated into pre-rendered OAR copy fields so
// RenderPolicyCopy can forward only the values emitted by reject/_reject.md
// when output observation is active.
func WithEmittedCopyFields(ctx context.Context, fields map[string][]hostsyntax.Encoded) context.Context {
	if ctx == nil || len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, emittedCopyFieldsKey{}, fields)
}

func emittedCopyFieldsFromContext(ctx context.Context) map[string][]hostsyntax.Encoded {
	if ctx == nil {
		return nil
	}
	fields, _ := ctx.Value(emittedCopyFieldsKey{}).(map[string][]hostsyntax.Encoded)
	return fields
}

// RenderPolicyCopy formats the copy already evaluated at the occurrence.
// [OAR-COPY-1] Its templates are not re-evaluated against later host state.
func RenderPolicyCopy(ctx context.Context, code, effect string, copy map[string]string, details map[string]any) (string, error) {
	whatKey := "what"
	what := strings.TrimSpace(copy["what"])
	if what == "" {
		whatKey = "title"
		what = strings.TrimSpace(copy["title"])
	}
	if what == "" {
		whatKey = "cause"
		what = strings.TrimSpace(copy["cause"])
	}
	if what == "" {
		whatKey = ""
		what = code
	}
	cause := strings.TrimSpace(copy["cause"])
	why := strings.TrimSpace(copy["why"])
	fix := strings.TrimSpace(copy["fix"])
	instead := strings.TrimSpace(copy["instead"])
	if pongoplain.ObservingOutput(ctx) {
		if fields := emittedCopyFieldsFromContext(ctx); len(fields) > 0 {
			emitted := emittedRejectValues(what, cause, why, fix, instead, whatKey, fields)
			ctx = pongoplain.WithEmittedValues(ctx, emitted...)
		}
	}
	return RenderGuidance(ctx, "reject/_reject", map[string]any{
		"code": code, "effect": effect, "category": "", "what": what,
		"execution": commandRecoveryView(details),
		"cause":     cause, "why": why, "fix": fix, "instead": instead,
	})
}

// emittedRejectValues mirrors reject/_reject.md's field visibility guards so
// provenance is credited only for fields the template actually emits.
func emittedRejectValues(what, cause, why, fix, instead, whatKey string, fields map[string][]hostsyntax.Encoded) []hostsyntax.Encoded {
	if len(fields) == 0 {
		return nil
	}
	var out []hostsyntax.Encoded
	if whatKey != "" {
		out = append(out, fields[whatKey]...)
	}
	if cause != "" && cause != what {
		out = append(out, fields["cause"]...)
	}
	if why != "" && why != cause && why != fix {
		out = append(out, fields["why"]...)
	}
	if fix != "" {
		out = append(out, fields["fix"]...)
	}
	if instead != "" && instead != fix {
		out = append(out, fields["instead"]...)
	}
	return out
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
