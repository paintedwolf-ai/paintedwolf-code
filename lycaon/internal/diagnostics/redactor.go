package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/webresearch"
)

// Redactor combines baseline scrubbing with catalog-backed secret matching.
type Redactor struct {
	matcher            *secretmatch.Matcher
	providerAssignment *regexp.Regexp
	providerNames      map[string]struct{}
}

// NewRedactor builds the artifact redactor from bundled catalogs.
func NewRedactor() (*Redactor, error) {
	names, err := providerSecretNames()
	if err != nil {
		return nil, err
	}
	matcher, err := secretmatch.BuildMatcher()
	if err != nil {
		return nil, fmt.Errorf("diagnostics secret matcher: %w", err)
	}
	lowerNames := make(map[string]struct{}, len(names))
	for _, name := range names {
		lowerNames[strings.ToLower(name)] = struct{}{}
	}
	return &Redactor{
		matcher:            matcher,
		providerAssignment: providerAssignmentRE(names),
		providerNames:      lowerNames,
	}, nil
}

// RedactJSON scrubs v before encoding it as indented JSON, preserving valid JSON structure.
func (r *Redactor) RedactJSON(ctx context.Context, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	scrubbed := r.redactJSONValue(ctx, observability.ScrubValue(decoded))
	return json.MarshalIndent(scrubbed, "", "  ")
}

func (r *Redactor) redactJSONValue(ctx context.Context, v any) any {
	switch val := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(val))
		for _, k := range keys {
			cleanKey := r.RedactText(ctx, k)
			var cleanVal any
			if r.isProviderSecretKey(k) {
				cleanVal = "[REDACTED]"
			} else {
				cleanVal = r.redactJSONValue(ctx, val[k])
			}
			targetKey := cleanKey
			if _, exists := out[targetKey]; exists {
				for n := 2; ; n++ {
					candidate := fmt.Sprintf("%s#%d", cleanKey, n)
					if _, taken := out[candidate]; !taken {
						targetKey = candidate
						break
					}
				}
			}
			out[targetKey] = cleanVal
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = r.redactJSONValue(ctx, elem)
		}
		return out
	case string:
		return r.RedactText(ctx, val)
	default:
		return val
	}
}

func (r *Redactor) isProviderSecretKey(key string) bool {
	if r == nil || len(r.providerNames) == 0 {
		return false
	}
	_, ok := r.providerNames[strings.ToLower(strings.TrimSpace(key))]
	return ok
}

// RedactText removes structured and catalog-backed secret material.
func (r *Redactor) RedactText(ctx context.Context, s string) (out string) {
	defer func() {
		if recover() != nil {
			out = "[REDACTED]"
		}
	}()
	out = observability.RedactCaptureText(s)
	if r == nil {
		return out
	}
	if r.providerAssignment != nil {
		out = r.providerAssignment.ReplaceAllString(out, "${1}[REDACTED]")
	}
	if r.matcher != nil {
		out = r.matcher.RedactString(ctx, out)
	}
	return out
}

func providerSecretNames() ([]string, error) {
	llmConfig, err := llm.LoadProviderConfig()
	if err != nil {
		return nil, fmt.Errorf("diagnostics model providers: %w", err)
	}
	webCatalog, err := webresearch.LoadCatalog()
	if err != nil {
		return nil, fmt.Errorf("diagnostics web research providers: %w", err)
	}
	set := make(map[string]struct{})
	for _, provider := range llmConfig.Providers {
		if name := strings.TrimSpace(provider.APIKeyEnv); name != "" {
			set[name] = struct{}{}
		}
	}
	for _, provider := range webCatalog.Entries() {
		if name := strings.TrimSpace(provider.APIKeyEnv); name != "" {
			set[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func providerAssignmentRE(names []string) *regexp.Regexp {
	if len(names) == 0 {
		return nil
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, regexp.QuoteMeta(name))
	}
	return regexp.MustCompile(`(?i)((?:["']?(?:` + strings.Join(parts, "|") + `)["']?)\s*[=:]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,}]+)`)
}
