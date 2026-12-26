package usernotice

import (
	"slices"
	"testing"
)

func TestContextSchemaRefusesDeclarationsThatContradictTheNotice(t *testing.T) {
	entry := func(message string, schema ContextSchema) Entry {
		return Entry{Title: "Title", Message: message, ContextSchema: schema}
	}
	for name, tc := range map[string]struct {
		entry   Entry
		refused bool
	}{
		"said fact":              {entry("{{ path }}", ContextSchema{Required: []string{"path"}}), false},
		"client fact":            {entry("text", ContextSchema{Required: []string{"blocker"}, Client: []string{"blocker"}}), false},
		"declared twice":         {entry("{{ path }}", ContextSchema{Required: []string{"path"}, Optional: []string{"path"}}), true},
		"client fact is said":    {entry("{{ path }}", ContextSchema{Required: []string{"path"}, Client: []string{"path"}}), true},
		"client fact undeclared": {entry("text", ContextSchema{Client: []string{"path"}}), true},
		"kind of nothing":        {entry("text", ContextSchema{Kinds: map[string]FactKind{"count": FactInteger}}), true},
		"unknown kind":           {entry("{{ count }}", ContextSchema{Required: []string{"count"}, Kinds: map[string]FactKind{"count": "whole"}}), true},
		"value for a person":     {entry("{{ hunks }}", ContextSchema{Required: []string{"hunks"}, Kinds: map[string]FactKind{"hunks": FactValue}}), true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateContextSchema("code", tc.entry); (err != nil) != tc.refused {
				t.Fatalf("validate = %v, want refused %t", err, tc.refused)
			}
		})
	}
}

func TestUnusedFactsAreThoseNeitherThePersonNorAClientReads(t *testing.T) {
	entry := Entry{
		Title:         "Title",
		Message:       `{% if current %}{{ branch }} "quoted" {{ "literal" }}{% endif %} literal`,
		Actions:       []string{"{{ action }}"},
		Notification:  &Notification{Discriminator: "reason"},
		ContextSchema: ContextSchema{Required: []string{"branch", "current", "action", "reason", "blocker", "literal"}, Client: []string{"blocker"}},
	}
	if got := entry.UnusedFacts(); !slices.Equal(got, []string{"literal"}) {
		t.Fatalf("unused facts = %v, want only the word in the copy", got)
	}
}
