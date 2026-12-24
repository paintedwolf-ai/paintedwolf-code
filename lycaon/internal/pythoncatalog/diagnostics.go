package pythoncatalog

import (
	"strconv"
	"strings"
)

// DiagnosticKind classifies an actionable Portable Python catalog failure.
type DiagnosticKind string

const (
	DiagnosticMissingDistribution DiagnosticKind = "missing_distribution"
	DiagnosticWrongImportName     DiagnosticKind = "wrong_import_name"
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

// diagnosticText is one refusal as the pack words it.
type diagnosticText struct {
	Message    helpPage `yaml:"message"`
	Suggestion helpPage `yaml:"suggestion"`
}

type diagnosticTexts struct {
	Format             helpPage       `yaml:"format"`
	Alternatives       helpPage       `yaml:"alternatives"`
	EmptyName          diagnosticText `yaml:"empty_name"`
	DistributionName   diagnosticText `yaml:"distribution_name"`
	ImportAlias        diagnosticText `yaml:"import_alias"`
	ImportCasing       diagnosticText `yaml:"import_casing"`
	Missing            diagnosticText `yaml:"missing"`
	Omitted            diagnosticText `yaml:"omitted"`
	Mutation           diagnosticText `yaml:"mutation"`
	ScriptUnadvertised diagnosticText `yaml:"script_unadvertised"`
	ScriptUnreadable   diagnosticText `yaml:"script_unreadable"`
	ScriptRepeated     diagnosticText `yaml:"script_repeated"`
	ScriptInvalid      diagnosticText `yaml:"script_invalid"`
	ScriptAbsent       diagnosticText `yaml:"script_absent"`
}

func (d diagnosticTexts) required() []helpPage {
	return []helpPage{
		d.Format, d.Alternatives, d.EmptyName.Message, d.DistributionName.Message, d.ImportAlias.Message,
		d.ImportCasing.Message, d.Missing.Message, d.Omitted.Message, d.Mutation.Message,
		d.ScriptUnadvertised.Message, d.ScriptUnreadable.Message, d.ScriptRepeated.Message,
		d.ScriptInvalid.Message, d.ScriptAbsent.Message,
	}
}

func (t diagnosticText) diagnose(kind DiagnosticKind, requested string, facts map[string]any) Diagnostic {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["requested"] = strconv.Quote(requested)
	out := Diagnostic{Kind: kind, Requested: requested, Message: t.Message.render(facts)}
	if t.Suggestion.template != nil {
		out.Suggestion = t.Suggestion.render(facts)
	}
	return out
}

// Format renders the diagnostic as concise text for stderr or tool feedback.
func (d Diagnostic) Format() string {
	return mustHelpText().guidance.Diagnostics.Format.render(map[string]any{
		"message":        d.Message,
		"available":      strings.Join(d.Available, ", "),
		"suggestion":     d.Suggestion,
		"external_route": d.ExternalRoute,
	})
}

// DiagnoseImport distinguishes wrong import names (when the distribution is installed under
// a different import spelling) from genuinely missing distributions.
func DiagnoseImport(manifest ImageManifest, requested string, managedRequestHelp bool) Diagnostic {
	guidance := mustHelpText().guidance
	texts := guidance.Diagnostics
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		out := texts.EmptyName.diagnose(DiagnosticMissingDistribution, requested, nil)
		out.ExternalRoute = ExternalPythonRoute
		return out
	}
	wrongName := func(text diagnosticText, dist DistributionRecord, importName string) Diagnostic {
		out := text.diagnose(DiagnosticWrongImportName, trimmed, map[string]any{"name": dist.Name, "version": dist.Version, "import": importName})
		out.Available = dist.Imports
		return out
	}
	// Check if caller passed a distribution name instead of its Python import name.
	if dist, ok := manifest.FindDistribution(trimmed); ok {
		return wrongName(texts.DistributionName, dist, dist.Imports[0])
	}
	// Check known legacy or misspelled import names.
	if targetImport, ok := guidance.ImportAliases[strings.ToLower(trimmed)]; ok {
		if dist, found := manifest.FindByImport(targetImport); found {
			return wrongName(texts.ImportAlias, dist, targetImport)
		}
	}
	// Check case-insensitive import mismatch (e.g. Jinja2 vs jinja2).
	for _, dist := range manifest.Distributions {
		for _, imp := range dist.Imports {
			if strings.EqualFold(imp, trimmed) && imp != trimmed {
				return wrongName(texts.ImportCasing, dist, imp)
			}
		}
	}
	if diagnostic, ok := diagnoseSubstitute(manifest, trimmed, managedRequestHelp); ok {
		return diagnostic
	}
	out := texts.Missing.diagnose(DiagnosticMissingDistribution, trimmed, nil)
	out.ExternalRoute = ExternalPythonRoute
	return out
}

// DiagnoseMutation reports an attempt to mutate the immutable Portable Python image.
func DiagnoseMutation(command string) Diagnostic {
	out := mustHelpText().guidance.Diagnostics.Mutation.diagnose(DiagnosticImageMutation, command, nil)
	out.ExternalRoute = ExternalPythonRoute
	return out
}
