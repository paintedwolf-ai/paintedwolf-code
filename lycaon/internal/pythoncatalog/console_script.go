package pythoncatalog

import (
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

var consoleTarget = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*(\.[A-Za-z_][A-Za-z_0-9]*)*:[A-Za-z_][A-Za-z_0-9]*(\.[A-Za-z_][A-Za-z_0-9]*)*$`)

// ConsoleEntry resolves one advertised CLI using only the immutable package
// mount. A console script's command name need not be its Python module name.
func (m ImageManifest) ConsoleEntry(packages fs.FS, name string) (string, *Diagnostic) {
	texts := mustHelpText().guidance.Diagnostics
	refuse := func(message helpPage) (string, *Diagnostic) {
		return "", &Diagnostic{Kind: DiagnosticUnknownCLI, Requested: name, Message: message.render(nil), Available: m.AdvertisedConsoleScripts()}
	}
	if _, _, ok := m.FindConsoleScript(name); !ok {
		return refuse(texts.ScriptUnadvertised)
	}
	files, err := fs.Glob(packages, "*.dist-info/entry_points.txt")
	if err != nil {
		return refuse(texts.ScriptUnreadable)
	}
	var target string
	for _, file := range files {
		data, err := fs.ReadFile(packages, file)
		if err != nil {
			return refuse(texts.ScriptUnreadable)
		}
		inScripts := false
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				inScripts = line == "[console_scripts]"
				continue
			}
			key, value, ok := strings.Cut(line, "=")
			if !inScripts || !ok || strings.TrimSpace(key) != name {
				continue
			}
			if target != "" {
				return refuse(texts.ScriptRepeated)
			}
			// Reject metadata attributed to a different distribution than the one
			// advertising the command, even if only one entry was found.
			declared := slices.ContainsFunc(m.Distributions, func(d DistributionRecord) bool {
				return path.Join(m.PackagesRoot, path.Dir(file)) == d.DistInfoPath && slices.Contains(d.ConsoleScripts, name)
			})
			value, _, _ = strings.Cut(value, "[")
			value = strings.TrimSpace(value)
			if !declared || !consoleTarget.MatchString(value) {
				return refuse(texts.ScriptInvalid)
			}
			target = value
		}
	}
	if target == "" {
		return refuse(texts.ScriptAbsent)
	}
	return target, nil
}
