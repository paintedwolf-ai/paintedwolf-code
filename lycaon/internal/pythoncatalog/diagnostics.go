package pythoncatalog

import (
	"fmt"
	"strings"
)

// DiagnosticKind classifies an actionable Portable Python catalog failure.
type DiagnosticKind string

const (
	DiagnosticMissingDistribution DiagnosticKind = "missing_distribution"
	DiagnosticWrongImportName     DiagnosticKind = "wrong_import_name"
	DiagnosticUnavailableExtra    DiagnosticKind = "unavailable_extra"
	DiagnosticUnknownCLI          DiagnosticKind = "unknown_cli"
	DiagnosticImageMutation       DiagnosticKind = "image_mutation"
)

// Diagnostic is a structured, actionable failure message derived from ImageManifest.
type Diagnostic struct {
	Kind          DiagnosticKind `json:"kind"`
	Requested     string         `json:"requested"`
	Message       string         `json:"message"`
	Available     []string       `json:"available,omitempty"`
	Suggestion    string         `json:"suggestion,omitempty"`
	ExternalRoute string         `json:"external_route,omitempty"`
}

// Format renders the diagnostic as concise text for stderr or tool feedback.
func (d Diagnostic) Format() string {
	var b strings.Builder
	b.WriteString(d.Message)
	if len(d.Available) > 0 {
		fmt.Fprintf(&b, " Available: %s.", strings.Join(d.Available, ", "))
	}
	if d.Suggestion != "" {
		fmt.Fprintf(&b, " %s", d.Suggestion)
	}
	if d.ExternalRoute != "" {
		fmt.Fprintf(&b, " For system or project environments, use `%s`.", d.ExternalRoute)
	}
	return b.String()
}

// DiagnoseImport distinguishes wrong import names (when the distribution is installed under
// a different import spelling) from genuinely missing distributions.
func DiagnoseImport(manifest ImageManifest, requested string, managedRequestHelp bool) Diagnostic {
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		return Diagnostic{
			Kind:          DiagnosticMissingDistribution,
			Requested:     requested,
			Message:       "Empty module or distribution name.",
			ExternalRoute: ExternalPythonRoute,
		}
	}
	// Check if caller passed a distribution name instead of its Python import name.
	if dist, ok := manifest.FindDistribution(trimmed); ok {
		return Diagnostic{
			Kind:       DiagnosticWrongImportName,
			Requested:  trimmed,
			Message:    fmt.Sprintf("%q is the distribution name for %s %s, not its Python import name.", trimmed, dist.Name, dist.Version),
			Available:  dist.Imports,
			Suggestion: fmt.Sprintf("Import %q instead.", dist.Imports[0]),
		}
	}
	// Check known legacy or misspelled import names.
	lower := strings.ToLower(trimmed)
	if targetImport, ok := mustDistributionGuidance().ImportAliases[lower]; ok {
		if dist, found := manifest.FindByImport(targetImport); found {
			return Diagnostic{
				Kind:       DiagnosticWrongImportName,
				Requested:  trimmed,
				Message:    fmt.Sprintf("Import %q is not provided; distribution %s %s exposes %q.", trimmed, dist.Name, dist.Version, targetImport),
				Available:  dist.Imports,
				Suggestion: fmt.Sprintf("Use `import %s`.", targetImport),
			}
		}
	}
	// Check case-insensitive import mismatch (e.g. Jinja2 vs jinja2).
	for _, dist := range manifest.Distributions {
		for _, imp := range dist.Imports {
			if strings.EqualFold(imp, trimmed) && imp != trimmed {
				return Diagnostic{
					Kind:       DiagnosticWrongImportName,
					Requested:  trimmed,
					Message:    fmt.Sprintf("Import %q has wrong casing; distribution %s %s exposes %q.", trimmed, dist.Name, dist.Version, imp),
					Available:  dist.Imports,
					Suggestion: fmt.Sprintf("Use `import %s`.", imp),
				}
			}
		}
	}
	if diagnostic, ok := diagnoseSubstitute(manifest, trimmed, managedRequestHelp); ok {
		return diagnostic
	}
	return Diagnostic{
		Kind:          DiagnosticMissingDistribution,
		Requested:     trimmed,
		Message:       fmt.Sprintf("Package or module %q is not installed in the fixed Portable Python image.", trimmed),
		Suggestion:    "Run `python -m pip list` to inspect installed packages.",
		ExternalRoute: ExternalPythonRoute,
	}
}

// DiagnoseMutation reports an attempt to mutate the immutable Portable Python image.
func DiagnoseMutation(command string) Diagnostic {
	return Diagnostic{
		Kind:          DiagnosticImageMutation,
		Requested:     command,
		Message:       fmt.Sprintf("%q cannot run because the Portable Python image has a fixed immutable package set; packages cannot be added or removed.", command),
		Suggestion:    "Use the installed launch packages or switch to a project environment.",
		ExternalRoute: ExternalPythonRoute,
	}
}
