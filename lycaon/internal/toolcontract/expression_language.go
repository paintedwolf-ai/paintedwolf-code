package toolcontract

import (
	"fmt"
	"slices"
	"strings"
)

// ExpressionLanguage declares the expressions a command accepts as option
// values. The command's evaluator and its help read the same terms.
type ExpressionLanguage struct {
	Syntax []string         `json:"syntax"`
	Kinds  []ExpressionKind `json:"kinds"`
	Terms  []ExpressionTerm `json:"terms"`
}

// ExpressionKind is one use of the language, selected by an option.
type ExpressionKind struct {
	Name   string `json:"name"`
	Option string `json:"option"`
	Result string `json:"result"`
}

// ExpressionTerm is one word of the language.
type ExpressionTerm struct {
	Names []string `json:"names"`
	// Kinds limits the term to these kinds; absent, every kind has it.
	Kinds   []string `json:"kinds,omitempty"`
	Form    string   `json:"form"`
	Meaning string   `json:"meaning"`
}

// In reports whether expressions of kind may use the term.
func (t ExpressionTerm) In(kind string) bool {
	return len(t.Kinds) == 0 || slices.Contains(t.Kinds, kind)
}

// Help describes every term an expression of kind may use.
func (l *ExpressionLanguage) Help(kind string) (string, bool) {
	if l == nil {
		return "", false
	}
	at := slices.IndexFunc(l.Kinds, func(k ExpressionKind) bool { return k.Name == kind })
	if at < 0 {
		return "", false
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s expression for %s\n%s\n\n%s\n\n", kind, l.Kinds[at].Option, l.Kinds[at].Result, strings.Join(l.Syntax, "\n"))
	width := 0
	for _, term := range l.Terms {
		if term.In(kind) {
			width = max(width, len(term.Form))
		}
	}
	for _, term := range l.Terms {
		if !term.In(kind) {
			continue
		}
		meaning := term.Meaning
		if len(term.Names) > 1 {
			meaning += " Also written " + strings.Join(term.Names[1:], ", ") + "."
		}
		fmt.Fprintf(&out, "%-*s  %s\n", width, term.Form, meaning)
	}
	return out.String(), true
}

func (l *ExpressionLanguage) validate(options map[string]bool) error {
	if l == nil {
		return nil
	}
	kinds := map[string]bool{}
	for _, kind := range l.Kinds {
		if kind.Name == "" || kinds[kind.Name] || !options[kind.Option] || kind.Result == "" {
			return fmt.Errorf("invalid or duplicate expression kind %q", kind.Name)
		}
		kinds[kind.Name] = true
	}
	names := map[string]bool{}
	for _, term := range l.Terms {
		if len(term.Names) == 0 || term.Form == "" || term.Meaning == "" {
			return fmt.Errorf("incomplete expression term %q", term.Names)
		}
		for _, name := range term.Names {
			if name == "" || names[name] {
				return fmt.Errorf("empty or duplicate expression term %q", name)
			}
			names[name] = true
		}
		for _, kind := range term.Kinds {
			if !kinds[kind] {
				return fmt.Errorf("expression term %q names unknown kind %q", term.Names[0], kind)
			}
		}
	}
	return nil
}

func (l *ExpressionLanguage) clone() *ExpressionLanguage {
	if l == nil {
		return nil
	}
	out := ExpressionLanguage{Syntax: slices.Clone(l.Syntax), Kinds: slices.Clone(l.Kinds), Terms: slices.Clone(l.Terms)}
	for i := range out.Terms {
		out.Terms[i].Names = slices.Clone(out.Terms[i].Names)
		out.Terms[i].Kinds = slices.Clone(out.Terms[i].Kinds)
	}
	return &out
}
