package usernotice

import (
	"fmt"
	"regexp"
	"slices"
)

// FactKind is the value a fact holds.
type FactKind string

const (
	FactText    FactKind = "text"
	FactInteger FactKind = "integer"
	FactNumber  FactKind = "number"
	FactBoolean FactKind = "boolean"
	FactTexts   FactKind = "texts"
	// FactValue is structured data that only a client reads.
	FactValue FactKind = "value"
)

// factGoTypes holds every kind and the Go type of its value.
var factGoTypes = map[FactKind]string{
	FactText: "string", FactInteger: "int", FactNumber: "float64", FactBoolean: "bool", FactTexts: "[]string", FactValue: "any",
}

// GoType is the Go type of a fact of this kind.
func (k FactKind) GoType() string { return factGoTypes[k] }

var factName = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// ContextSchema declares the facts a notice is rendered from.
type ContextSchema struct {
	// Required facts are always sent; a refusal with an Optional one omits it when empty.
	Required []string `yaml:"required"`
	Optional []string `yaml:"optional"`
	// Client lists the facts that Den acts on and the copy does not say.
	Client []string `yaml:"client"`
	// Kinds names the facts that are not text.
	Kinds map[string]FactKind `yaml:"kinds"`
}

// Facts lists every declared fact in declaration order.
func (s ContextSchema) Facts() []string { return slices.Concat(s.Required, s.Optional) }

// Kind returns the value a declared fact holds.
func (s ContextSchema) Kind(fact string) FactKind {
	if kind, ok := s.Kinds[fact]; ok {
		return kind
	}
	return FactText
}

// UnusedFacts lists the declared facts that neither the notice says nor a client reads.
func (e Entry) UnusedFacts() []string {
	return slices.DeleteFunc(e.ContextSchema.Facts(), func(fact string) bool {
		return e.says(fact) || slices.Contains(e.ContextSchema.Client, fact)
	})
}

func validateContextSchema(code string, entry Entry) error {
	label := "user_notices." + code + ": context_schema"
	schema := entry.ContextSchema
	facts := schema.Facts()
	for i, fact := range facts {
		if !factName.MatchString(fact) {
			return fmt.Errorf("%s: %q is not a fact name", label, fact)
		}
		if slices.Contains(facts[:i], fact) {
			return fmt.Errorf("%s: fact %q is declared twice", label, fact)
		}
		client := slices.Contains(schema.Client, fact)
		if schema.Kind(fact) == FactValue && !client {
			return fmt.Errorf("%s: fact %q is a value, which only a client can read", label, fact)
		}
		if client && entry.says(fact) {
			return fmt.Errorf("%s: fact %q is said by the notice; take it out of client", label, fact)
		}
	}
	for _, fact := range schema.Client {
		if !slices.Contains(facts, fact) {
			return fmt.Errorf("%s: client fact %q is not declared", label, fact)
		}
	}
	for fact, kind := range schema.Kinds {
		if !slices.Contains(facts, fact) {
			return fmt.Errorf("%s: kind of undeclared fact %q", label, fact)
		}
		if kind.GoType() == "" || kind == FactText {
			return fmt.Errorf("%s: fact %q has unknown kind %q", label, fact, kind)
		}
	}
	return nil
}

var (
	templateCode    = regexp.MustCompile(`(?s)\{\{.*?\}\}|\{%.*?%\}`)
	templateLiteral = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	templateName    = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

// says reports whether fact shapes the notice's copy, buttons or placement.
func (e Entry) says(fact string) bool {
	if e.Notification != nil && e.Notification.Discriminator == fact {
		return true
	}
	copy := noticeCopyFromEntry(e)
	for _, text := range append([]string{copy.Title, copy.Message, copy.SuggestedAction}, copy.Actions...) {
		for _, code := range templateCode.FindAllString(text, -1) {
			if slices.Contains(templateName.FindAllString(templateLiteral.ReplaceAllString(code, ""), -1), fact) {
				return true
			}
		}
	}
	return false
}
