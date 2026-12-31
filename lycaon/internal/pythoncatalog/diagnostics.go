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
	EmptyName          helpPage       `yaml:"empty_name"`
	DistributionName   diagnosticText `yaml:"distribution_name"`
	ImportAlias        diagnosticText `yaml:"import_alias"`
	ImportCasing       diagnosticText `yaml:"import_casing"`
	Missing            diagnosticText `yaml:"missing"`
	Omitted            helpPage       `yaml:"omitted"`
	Mutation           diagnosticText `yaml:"mutation"`
	ScriptUnadvertised helpPage       `yaml:"script_unadvertised"`
	ScriptUnreadable   helpPage       `yaml:"script_unreadable"`
	ScriptRepeated     helpPage       `yaml:"script_repeated"`
	ScriptInvalid      helpPage       `yaml:"script_invalid"`
	ScriptAbsent       helpPage       `yaml:"script_absent"`
	PipUsage           helpPage       `yaml:"pip_usage"`
	PipUnsupported     helpPage       `yaml:"pip_unsupported"`
	DatabaseLimit      helpPage       `yaml:"database_limit"`
	DatabaseReplyLimit helpPage       `yaml:"database_reply_limit"`
	ChangesNotSaved    helpPage       `yaml:"changes_not_saved"`
}

func (d diagnosticTexts) required() []helpPage {
	pages := []helpPage{
		d.Format, d.Alternatives, d.EmptyName, d.Omitted, d.PipUsage, d.PipUnsupported, d.DatabaseLimit, d.DatabaseReplyLimit, d.ChangesNotSaved,
		d.ScriptUnadvertised, d.ScriptUnreadable, d.ScriptRepeated, d.ScriptInvalid, d.ScriptAbsent,
	}
	for _, text := range []diagnosticText{d.DistributionName, d.ImportAlias, d.ImportCasing, d.Missing, d.Mutation} {
		pages = append(pages, text.Message, text.Suggestion)
	}
	return pages
}

func (t diagnosticText) diagnose(kind DiagnosticKind, requested string, facts map[string]any) Diagnostic {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["requested"] = strconv.Quote(requested)
	return Diagnostic{Kind: kind, Requested: requested, Message: t.Message.render(facts), Suggestion: t.Suggestion.render(facts)}
}

// Format renders the diagnostic as concise text for stderr or tool feedback.
func (d Diagnostic) Format() string {
	return mustHelpText().guidance.Diagnostics.Format.render(map[string]any{
		"kind":           string(d.Kind),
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
		return Diagnostic{Kind: DiagnosticMissingDistribution, Requested: requested, Message: texts.EmptyName.render(nil), ExternalRoute: ExternalPythonRoute}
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

// DatabaseLimit says which limit of the host ended a database statement: its
// time in seconds, or its work in SQLite instructions.
func DatabaseLimit(seconds, instructions int64) string {
	return mustHelpText().guidance.Diagnostics.DatabaseLimit.render(map[string]any{"seconds": seconds, "instructions": instructions})
}

// DatabaseReplyLimit says which limit an answer of a session database did not
// fit: the size of one answer, or what one run may read in all.
func DatabaseReplyLimit(bytes int64, run bool) string {
	return mustHelpText().guidance.Diagnostics.DatabaseReplyLimit.render(map[string]any{"mebibytes": bytes >> 20, "run": run})
}

// ChangesNotSaved says which file changes of a program that ended did not reach
// the project, and which did. Without a reason, its database access ended.
func ChangesNotSaved(unsaved, saved []string, reason string) string {
	return mustHelpText().guidance.Diagnostics.ChangesNotSaved.render(map[string]any{
		"unsaved": strings.Join(unsaved, ", "), "saved": strings.Join(saved, ", "), "reason": reason,
	})
}
