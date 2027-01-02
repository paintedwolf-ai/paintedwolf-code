package toolreach

import "github.com/lycaon/lycaon/internal/toolcontract"

// FormTool pairs a callable form tool name with its native command argv builder.
type FormTool struct {
	Name string
	Argv func(map[string]any) []string
}

var formRegistry = []FormTool{
	{Name: toolcontract.ToolSummarize, Argv: SummarizeArgv},
	{Name: toolcontract.ToolSurveyRepo, Argv: SurveyRepoArgv},
	{Name: toolcontract.ToolCodeRewrite, Argv: CodeRewriteArgv},
}

// FormTools returns the registered form tools in deterministic order.
func FormTools() []FormTool {
	out := make([]FormTool, len(formRegistry))
	copy(out, formRegistry)
	return out
}

// FormCommand is the program a form tool runs, quoted as the host submits it.
func FormCommand(tool string, args map[string]any) (string, bool) {
	for _, entry := range formRegistry {
		if entry.Name == tool {
			return QuoteProgram(entry.Argv(args)), true
		}
	}
	return "", false
}

func stringArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}

func appendValue(words []string, flag, value string) []string {
	if value == "" {
		return words
	}
	return append(words, flag, value)
}

func appendPaths(words []string, args map[string]any) []string {
	words = appendValue(words, "--path", stringArg(args, "path"))
	list, _ := args["paths"].([]any)
	for _, item := range list {
		if path, ok := item.(string); ok {
			words = appendValue(words, "--path", path)
		}
	}
	return words
}

// SummarizeArgv maps the summarize tool's arguments onto its form.
func SummarizeArgv(args map[string]any) []string {
	words := appendPaths([]string{"summarize"}, args)
	words = appendValue(words, "--content", stringArg(args, "content"))
	words = appendValue(words, "--focus", stringArg(args, "task"))
	words = appendValue(words, "--pattern", stringArg(args, "pattern"))
	return appendValue(words, "--cursor", stringArg(args, "cursor"))
}

// SurveyRepoArgv maps the survey_repo tool's arguments onto its form.
func SurveyRepoArgv(args map[string]any) []string {
	words := appendValue([]string{"repo-map"}, "--path", stringArg(args, "path"))
	return appendValue(words, "--bundle", stringArg(args, "bundle"))
}

// CodeRewriteArgv maps the code_rewrite tool's arguments onto its form.
func CodeRewriteArgv(args map[string]any) []string {
	words := []string{"code-rewrite", "--pattern", stringArg(args, "pattern"), "--rewrite", stringArg(args, "rewrite")}
	words = appendPaths(words, args)
	if recursive, _ := args["recursive"].(bool); recursive {
		words = append(words, "--recursive")
	}
	if dryRun, _ := args["dry_run"].(bool); dryRun {
		words = append(words, "--dry-run")
	}
	words = appendValue(words, "--lang", stringArg(args, "lang"))
	return appendValue(words, "--syntax-override-reason", stringArg(args, "syntax_override_reason"))
}
