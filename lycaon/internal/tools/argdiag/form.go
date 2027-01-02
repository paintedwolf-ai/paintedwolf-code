package argdiag

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Form is what a value of a schema looks like: what its author needs to write
// one that is accepted. String states all of it.
type Form struct {
	// Type is the JSON type, or empty for any value.
	Type string
	// Values are the only texts that are accepted.
	Values  []string
	Pattern string
	// Min and Max bound the characters of a text, the entries of an array or a
	// number.
	Min, Max *int64
	Unique   bool
	Items    *Form
	Members  []Member
	// Open marks an object that also takes members it does not name.
	Open bool
	// Either are forms of which the value takes one.
	Either []Form
}

// Member is one named value of an object.
type Member struct {
	Name     string
	Required bool
	Form     Form
}

// FormOf reads the form that a schema declares. Members are sorted, the required
// ones first.
func FormOf(schema map[string]any) Form {
	f := Form{}
	f.Type, _ = schema["type"].(string)
	f.Values = outlineEnum(schema["enum"])
	f.Pattern, _ = schema["pattern"].(string)
	f.Unique, _ = schema["uniqueItems"].(bool)
	lower, upper := "minimum", "maximum"
	switch f.Type {
	case "string":
		lower, upper = "minLength", "maxLength"
	case "array":
		lower, upper = "minItems", "maxItems"
	}
	f.Min, f.Max = schemaInteger(schema[lower]), schemaInteger(schema[upper])
	if items, ok := schema["items"].(map[string]any); ok {
		item := FormOf(items)
		f.Items = &item
	}
	for _, name := range []string{"anyOf", "oneOf"} {
		branches, _ := schema[name].([]any)
		for _, branch := range branches {
			if one, ok := branch.(map[string]any); ok && one["type"] != nil {
				f.Either = append(f.Either, FormOf(one))
			}
		}
	}
	properties, _ := schema["properties"].(map[string]any)
	required := requiredNames(schema)
	for name, raw := range properties {
		property, _ := raw.(map[string]any)
		f.Members = append(f.Members, Member{Name: name, Required: slices.Contains(required, name), Form: FormOf(property)})
	}
	sort.Slice(f.Members, func(i, j int) bool {
		a, b := f.Members[i], f.Members[j]
		if a.Required != b.Required {
			return a.Required
		}
		return a.Name < b.Name
	})
	f.Open = f.Type == "object" && !closedObject(schema)
	return f
}

func requiredNames(schema map[string]any) []string {
	switch list := schema["required"].(type) {
	case []string:
		return list
	case []any:
		names := make([]string, 0, len(list))
		for _, raw := range list {
			if name, ok := raw.(string); ok {
				names = append(names, name)
			}
		}
		return names
	}
	return nil
}

func schemaInteger(raw any) *int64 {
	var n int64
	switch v := raw.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		n = int64(v)
	default:
		return nil
	}
	return &n
}

// String writes the form in one line: `?` after a member that may be left out,
// `|` between allowed texts, `[…]` around the entries of an array, and a bound or
// pattern in parentheses after the type it holds for.
func (f Form) String() string {
	if len(f.Either) > 0 {
		forms := make([]string, len(f.Either))
		for i, one := range f.Either {
			forms[i] = one.String()
		}
		return strings.Join(forms, " or ")
	}
	switch {
	case len(f.Values) > 0:
		return strings.Join(f.Values, "|")
	case f.Type == "object":
		parts := make([]string, 0, len(f.Members)+1)
		for _, m := range f.Members {
			mark := "?"
			if m.Required {
				mark = ""
			}
			parts = append(parts, m.Name+mark+": "+m.Form.String())
		}
		if len(f.Members) == 0 && f.Open {
			parts = append(parts, "...")
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case f.Type == "array":
		item := "..."
		if f.Items != nil {
			item = f.Items.String()
		}
		return "[" + item + "]" + f.limits("entries")
	case f.Type == "string":
		return "text" + f.limits("characters")
	case f.Type == "":
		return "..."
	}
	return f.Type + f.limits("")
}

func (f Form) limits(unit string) string {
	var limits []string
	// Every text and list that has to have something in it is common enough to go
	// by a word.
	if f.Min != nil && *f.Min == 1 && f.Max == nil && unit != "" {
		limits = append(limits, "not empty")
	} else if f.Min != nil || f.Max != nil {
		bound := ""
		switch {
		case f.Max != nil && *f.Max == 0 && unit != "":
			bound, unit = "empty", ""
		case f.Min != nil && f.Max != nil && *f.Min == *f.Max:
			bound = fmt.Sprintf("exactly %d", *f.Min)
		case f.Min != nil && f.Max != nil:
			bound = fmt.Sprintf("%d to %d", *f.Min, *f.Max)
		case f.Min != nil:
			bound = fmt.Sprintf("at least %d", *f.Min)
		default:
			bound = fmt.Sprintf("at most %d", *f.Max)
		}
		limits = append(limits, strings.TrimSpace(bound+" "+unit))
	}
	if f.Unique {
		limits = append(limits, "none twice")
	}
	if f.Pattern != "" {
		limits = append(limits, "matching "+f.Pattern)
	}
	if len(limits) == 0 {
		return ""
	}
	return " (" + strings.Join(limits, ", ") + ")"
}
