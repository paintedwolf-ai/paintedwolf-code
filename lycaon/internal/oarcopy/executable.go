package oarcopy

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

//go:embed executable_facts.json
var executableFactsJSON []byte

// executableFacts declares the host facts whose text a reader runs or
// submits, and the grammar that text must be encoded for. The published
// fact type stays a string (or list of strings); the grammar is host-only.
var executableFacts = loadExecutableFacts()

func loadExecutableFacts() map[string]hostsyntax.Grammar {
	var out map[string]hostsyntax.Grammar
	if err := json.Unmarshal(executableFactsJSON, &out); err != nil {
		panic(fmt.Sprintf("oarcopy: decode executable_facts.json: %v", err))
	}
	return out
}

// IsExecutable reports whether the host fact, by its bare or published name,
// holds text a reader runs or submits.
func IsExecutable(name string) bool {
	_, ok := executableFacts[strings.TrimPrefix(name, HostFactNamespace+".")]
	return ok
}

// ExecutableText renders value for the executable host fact name. It reports
// false unless an encoder of the fact's grammar built value.
func ExecutableText(name string, value any) (any, bool) {
	grammar, ok := executableFacts[strings.TrimPrefix(name, HostFactNamespace+".")]
	if !ok {
		return nil, false
	}
	return executableText(grammar, value)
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
