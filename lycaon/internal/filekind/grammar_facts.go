package filekind

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/odvcencio/gotreesitter/grammars"
)

// CallableGrammar declares where a grammar keeps the parts of a callable
// declaration. The grammar support catalog documents the fields and the path
// syntax; repomap resolves the paths.
type CallableGrammar struct {
	Body          []string            `yaml:"body"`
	Scopes        map[string][]string `yaml:"scopes"`
	ScopeHeads    PathMatch           `yaml:"scope_heads"`
	Sections      map[string]string   `yaml:"sections"`
	OwnScope      []string            `yaml:"own_scope"`
	QualifiedName PathMatch           `yaml:"qualified_name"`
	Wraps         []string            `yaml:"wraps"`
	Prefixes      []string            `yaml:"prefixes"`
	Bindings      map[string]Binding  `yaml:"bindings"`
}

// PathMatch is the condition that what a path leads to is one of these.
type PathMatch struct {
	At  string   `yaml:"at"`
	Are []string `yaml:"are"`
}

// Binding is a statement that gives a callable value its name.
type Binding struct {
	Name      string   `yaml:"name"`
	Value     string   `yaml:"value"`
	Callables []string `yaml:"callables"`
	Kind      string   `yaml:"kind"`
	Statement []string `yaml:"statement"`
}

type identifierRules struct {
	Family     string `yaml:"family"`
	IgnoreCase bool   `yaml:"ignore_case"`
	Prefix     string `yaml:"prefix"`
	Quotes     string `yaml:"quotes"`
}

// checkFacts refuses an entry that offers a feature without the facts it needs.
func (entry grammarSupport) checkFacts() error {
	if entry.StructuralNavigation && len(entry.Comments) == 0 {
		return fmt.Errorf("grammar support: %q needs comments", entry.Name)
	}
	callable := entry.Callable
	if callable == nil {
		return nil
	}
	if !entry.StructuralNavigation || len(callable.Body) == 0 || callable.Scopes == nil {
		return fmt.Errorf("grammar support: callable %q needs structural_navigation, body and scopes", entry.Name)
	}
	for kind := range callable.Sections {
		if _, ok := callable.Scopes[kind]; !ok {
			return fmt.Errorf("grammar support: %q section %q is no scope", entry.Name, kind)
		}
	}
	for _, kind := range slices.Sorted(maps.Keys(callable.Bindings)) {
		binding := callable.Bindings[kind]
		if binding.Name == "" || binding.Value == "" || binding.Kind == "" || len(binding.Callables) == 0 {
			return fmt.Errorf("grammar support: %q binding %q needs name, value, kind and callables", entry.Name, kind)
		}
	}
	return nil
}

// GrammarPathNames lists the field and kind names in a catalog path.
func GrammarPathNames(path string) []string {
	var names []string
	for _, step := range strings.Split(path, "/") {
		if _, after, ok := strings.Cut(step, "::"); ok {
			step = after
		}
		if name, _, _ := strings.Cut(step, "["); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// CallableFacts returns the callable declaration facts of lang's grammar, or nil
// when it has no user-authored callables.
func CallableFacts(lang string) *CallableGrammar {
	return supportFor(parentGrammar(lang)).Callable
}

// CommentKinds returns the node kinds of lang that hold only comments.
func CommentKinds(lang string) []string {
	return supportFor(parentGrammar(lang)).Comments
}

func registeredGrammar(name string) bool {
	entry := grammars.DetectLanguageByName(name)
	return entry != nil && entry.Name == name
}
