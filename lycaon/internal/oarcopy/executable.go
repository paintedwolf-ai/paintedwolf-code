package oarcopy

import (
	"fmt"
	"sort"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// executableFacts declares the host facts whose text a reader runs or
// submits, and the grammar that text must be encoded for. The published
// fact type stays a string (or list of strings); the grammar is host-only.
var executableFacts = map[string]hostsyntax.Grammar{
	"archive_tar_extract_call":     hostsyntax.GrammarShell,
	"archive_tar_list_call":        hostsyntax.GrammarShell,
	"archive_unzip_stream_call":    hostsyntax.GrammarShell,
	"admitted_archive_forms":       hostsyntax.GrammarShell,
	"admitted_file_read_forms":     hostsyntax.GrammarShell,
	"admitted_mutation_forms":      hostsyntax.GrammarShell,
	"admitted_range_read_forms":    hostsyntax.GrammarShell,
	"admitted_raw_read_forms":      hostsyntax.GrammarShell,
	"admitted_secret_config_forms": hostsyntax.GrammarShell,
	"command_loader_call":          hostsyntax.GrammarToolCall,
	"evidence_recall_call":         hostsyntax.GrammarToolCall,
	"overlay_preview_call":         hostsyntax.GrammarToolCall,
	"python_output_path":           hostsyntax.GrammarPython,
	"secret_jq_edit_call":          hostsyntax.GrammarShell,
	"shell_output_path":            hostsyntax.GrammarShell,
	"tool_recall_call":             hostsyntax.GrammarJSON,
	"uncompressed_reader_call":     hostsyntax.GrammarToolCall,
	"watch_inspect_call":           hostsyntax.GrammarToolCall,
}

// ExecutableFacts returns every executable host fact and its grammar.
func ExecutableFacts() map[string]hostsyntax.Grammar {
	out := make(map[string]hostsyntax.Grammar, len(executableFacts))
	for name, grammar := range executableFacts {
		out[name] = grammar
	}
	return out
}

// executableText renders an executable fact's value. It accepts only values
// an encoder built for the fact's grammar, alone or as a list; anything else,
// including plain strings, is refused and the fact is left unset.
func executableText(grammar hostsyntax.Grammar, value any) (any, bool) {
	switch v := value.(type) {
	case nil:
		return nil, true
	case hostsyntax.Value:
		if v.Grammar() != grammar {
			return nil, false
		}
		return v.String(), true
	case []hostsyntax.Shell:
		if grammar != hostsyntax.GrammarShell {
			return nil, false
		}
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = item.String()
		}
		return out, true
	}
	return nil, false
}

// ExecutableFixture builds an executable fact's value from a scenario's
// structured form through the fact's encoder: shell takes a word list (or a
// list of them for list facts), python {folder, path}, tool_call {tool, args,
// partial}, and json any value. It reports false for a key that is not
// executable or a form its grammar does not take.
func ExecutableFixture(name string, raw any) (any, bool) {
	grammar, ok := executableFacts[name]
	if !ok {
		return nil, false
	}
	switch grammar {
	case hostsyntax.GrammarShell:
		return shellFixture(raw)
	case hostsyntax.GrammarPython:
		spec, ok := raw.(map[string]any)
		folder, _ := spec["folder"].(string)
		path, _ := spec["path"].(string)
		if !ok || folder == "" {
			return nil, false
		}
		return hostsyntax.PythonFolderPath(folder, path), true
	case hostsyntax.GrammarToolCall:
		spec, ok := raw.(map[string]any)
		tool, _ := spec["tool"].(string)
		if !ok || tool == "" {
			return nil, false
		}
		args, _ := spec["args"].(map[string]any)
		partial, _ := spec["partial"].(bool)
		return hostsyntax.NewToolCall(tool, args, partial), true
	case hostsyntax.GrammarJSON:
		if _, isText := raw.(string); isText {
			return nil, false
		}
		value, err := hostsyntax.NewJSON(raw)
		return value, err == nil
	}
	return nil, false
}

func shellFixture(raw any) (any, bool) {
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	if words, ok := fixtureWords(items); ok && len(words) > 0 {
		return hostsyntax.ShellCommand(words...), true
	}
	commands := make([]hostsyntax.Shell, 0, len(items))
	for _, item := range items {
		list, _ := item.([]any)
		words, ok := fixtureWords(list)
		if !ok || len(words) == 0 {
			return nil, false
		}
		commands = append(commands, hostsyntax.ShellCommand(words...))
	}
	return commands, true
}

func fixtureWords(items []any) ([]string, bool) {
	out := make([]string, len(items))
	for i, item := range items {
		word, ok := item.(string)
		if !ok {
			return nil, false
		}
		out[i] = word
	}
	return out, true
}

// CheckScenarioVars refuses scenario variables that give an executable fact
// in a form its encoder does not take, plain text included, so a fixture
// cannot render a hand-built command or call.
func CheckScenarioVars(vars map[string]any) error {
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		grammar, ok := executableFacts[name]
		if !ok {
			continue
		}
		if _, ok := ExecutableFixture(name, vars[name]); !ok {
			return fmt.Errorf("%s is %s text the host encodes; give its structured form, not text", name, grammar)
		}
	}
	return nil
}
