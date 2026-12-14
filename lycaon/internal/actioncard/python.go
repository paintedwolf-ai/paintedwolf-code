package actioncard

import (
	"cmp"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/rivo/uniseg"
)

const (
	pythonTitleMaxGraphemes = 72
	pythonTitleMaxBytes     = 256
)

func init() {
	register(pythonResult, "python")
}

// PythonTitle computes the row title for a direct python call from its screened
// arguments. Both ForCall and ForResult use it so the title never changes while
// running, after settling, or after reopening.
func PythonTitle(args map[string]any, purposeRedacted bool) string {
	if !purposeRedacted {
		if cleaned := BoundPythonTitleValue(stringArg(args, "purpose")); cleaned != "" {
			return cleaned
		}
	}
	if cleaned := BoundPythonTitleValue(stringArg(args, "script")); cleaned != "" {
		return boundGraphemes("Run "+cleaned, pythonTitleMaxGraphemes, pythonTitleMaxBytes)
	}
	if cleaned := BoundPythonTitleValue(stringArg(args, "module")); cleaned != "" {
		return boundGraphemes("Run module "+cleaned, pythonTitleMaxGraphemes, pythonTitleMaxBytes)
	}
	return "Run Python"
}

// BoundPythonTitleValue returns the bounded plain-text display projection of a
// screened Python title-bearing argument (purpose, script, or module), or "" if
// it is blank, control-only, contains a host redaction marker, or its first
// grapheme cluster exceeds the byte budget.
func BoundPythonTitleValue(raw string) string {
	if raw == "" || strings.Contains(raw, secretmatch.RedactedMarker) {
		return ""
	}
	cleaned := cleanPythonTitleText(raw)
	if cleaned == "" {
		return ""
	}
	return boundGraphemes(cleaned, pythonTitleMaxGraphemes, pythonTitleMaxBytes)
}

func stringArg(args map[string]any, key string) string {
	raw, _ := args[key].(string)
	return raw
}

func cleanPythonTitleText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	pendingSpace := false
	for _, r := range raw {
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				pendingSpace = true
			}
			continue
		}
		if unicode.IsControl(r) || isBidiControl(r) {
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isBidiControl(r rune) bool {
	switch {
	case r == 0x061C, r == 0x200E, r == 0x200F:
		return true
	case r >= 0x202A && r <= 0x202E:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	default:
		return false
	}
}

func boundGraphemes(s string, maxGraphemes, maxBytes int) string {
	if maxGraphemes <= 0 || maxBytes <= 0 || s == "" {
		return ""
	}
	rest := s
	state := -1
	count := 0
	cutAt := 0
	for len(rest) > 0 {
		cluster, next, _, nextState := uniseg.FirstGraphemeClusterInString(rest, state)
		if count >= maxGraphemes || cutAt+len(cluster) > maxBytes {
			return strings.TrimRight(s[:cutAt], " ")
		}
		cutAt += len(cluster)
		count++
		rest, state = next, nextState
	}
	return s
}

func pythonRanText(args map[string]any) string {
	for _, key := range []string{"script", "module", "code"} {
		raw := stringArg(args, key)
		if raw == "" || strings.Contains(raw, secretmatch.RedactedMarker) {
			continue
		}
		if text := toolpresentation.TitleForKeys(args, key); text != "" {
			return text
		}
	}
	return ""
}

func pythonResult(in ResultInput) Parts {
	result := in.Result
	parts := Parts{Ran: pythonRanText(result.ToolArgs)}
	if fact, ok := factOf(result.CardFacts, api.ActionFactResult); ok {
		switch fact.Outcome {
		case "failed", "interrupted", "refused":
			parts.Status = statusError
		case "passed", "completed":
			parts.Status = statusDone
		}
	}
	if cmp.Or(parts.Status, descriptorStatus(result)) == statusError {
		parts.Row = []api.ActionFactKind{api.ActionFactResult, api.ActionFactChanged}
		return parts
	}
	if hasPythonChanges(result) {
		parts.Row = []api.ActionFactKind{api.ActionFactChanged}
	} else {
		parts.Row = []api.ActionFactKind{api.ActionFactResult}
	}
	return parts
}

func hasPythonChanges(result api.ToolResult) bool {
	if fact, ok := factOf(result.CardFacts, api.ActionFactChanged); ok && (fact.Files > 0 || fact.Created > 0) {
		return true
	}
	return len(result.FileEditPreviews) > 0 || result.FileEditsOmitted > 0
}
