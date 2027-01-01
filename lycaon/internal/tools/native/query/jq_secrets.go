package query

import (
	"slices"
	"strings"

	"github.com/itchyny/gojq"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

// jqPlacesSecrets reports that every secret among jq's words is the text of a
// variable or stands in the filter, where the filter's check finds it.
func jqPlacesSecrets(marked *commandprogram.MarkedWords, bound commandprogram.BoundArgv, operands queryOperands) bool {
	if marked == nil {
		return false
	}
	words := 0
	for _, field := range marked.Argv {
		if commandprogram.HoldsSecretMark(field.Value) {
			words++
		}
	}
	for _, item := range bound.Items {
		if item.Option != nil && item.Option.Key == "--arg" && len(item.Option.Values) == 2 &&
			!managedwrite.NamesSecret(item.Option.Values[0].Value) && managedwrite.NamesSecret(item.Option.Values[1].Value) {
			words--
		}
	}
	if operands.query != nil && managedwrite.NamesSecret(operands.query.Value) {
		words--
	}
	return words == 0
}

// jqSecrets runs a filter in which secrets are placed but never read.
type jqSecrets struct {
	inv   *invocation
	marks *commandprogram.SecretMarks
}

// placeSecrets marks the secrets of a jq run. It returns the filter to compile
// and nil when the run has none.
func (inv *invocation) placeSecrets(query string, variables []nativejq.Variable) (string, *jqSecrets, error) {
	if inv.request.Marked == nil {
		return query, nil, nil
	}
	s := &jqSecrets{inv: inv, marks: inv.request.Marks}
	var names []string
	for i, v := range variables {
		if s.mark(&variables[i].Value) {
			names = append(names, v.Name)
		}
	}
	if slices.ContainsFunc(inv.request.Marked.Environment, commandprogram.HoldsSecretMark) {
		names = append(names, "ENV")
	}
	mark := s.marks.Mark
	if _, file := inv.value("-f"); file {
		// A filter read from a file states no secret.
		mark = func(text string) string { return text }
	}
	program, err := managedwrite.PlaceSecrets(inv.name(), query, mark, names)
	return program, s, err
}

func (s *jqSecrets) mark(value *any) bool {
	switch v := (*value).(type) {
	case string:
		marked := s.marks.Mark(v)
		*value = marked
		return marked != v
	case *gojq.OrderedObject:
		held := false
		for _, key := range v.Keys() {
			child, _ := v.Get(key)
			if s.mark(&child) {
				v.Set(key, child)
				held = true
			}
		}
		return held
	default:
		return false
	}
}

// functions are the host's own encoding and comparison.
func (s *jqSecrets) functions() []gojq.CompilerOption {
	if s == nil {
		return nil
	}
	return []gojq.CompilerOption{
		gojq.WithFunction(managedwrite.EncodeFunction, 1, 1, s.encode),
		gojq.WithFunction(managedwrite.SameFunction, 3, 3, s.compare),
	}
}

func (s *jqSecrets) encode(v any, args []any) any {
	format, _ := args[0].(string)
	text, isText := v.(string)
	switch {
	case len(markedTexts(v, nil)) == 0:
		out, err := managedwrite.EncodeText(format, v)
		if err != nil {
			return err
		}
		return out
	case !isText:
		return safecmd.Reject(policycode.SecretValueOpaque, map[string]any{
			"native_command": s.inv.name(), "secret_expression": format, "secret_expression_structure": true,
		})
	case format == "@text":
		return text
	}
	return s.marks.Derive(text, func(value string) (string, error) { return managedwrite.EncodeText(format, value) })
}

// compare answers with the values, under the approval of any other comparison.
func (s *jqSecrets) compare(_ any, args []any) any {
	left, right := args[1], args[2]
	wanted := args[0] == "=="
	texts := markedTexts(right, markedTexts(left, nil))
	if len(texts) == 0 || gojq.TypeOf(left) != gojq.TypeOf(right) {
		return gojq.Compare(left, right) == 0 == wanted
	}
	compare := s.marks.Comparison()
	if compare == nil {
		return safecmd.Reject(policycode.SecretValueOpaque, map[string]any{"opaque_operation": s.inv.name() + " =="})
	}
	public := make([]string, len(texts))
	for i, text := range texts {
		public[i] = s.marks.Public(text)
	}
	equal, err := compare(s.inv.ctx, public, func(values []string) (bool, error) {
		fill := func(text string) string {
			if i := slices.Index(texts, text); i >= 0 {
				return values[i]
			}
			return text
		}
		return gojq.Compare(replaceTexts(left, fill), replaceTexts(right, fill)) == 0, nil
	})
	if err != nil {
		return err
	}
	return equal == wanted
}

// spell gives a result the text that stands for it in the output: inside JSON
// the value is escaped as the printer escapes any other text.
func (s *jqSecrets) spell(v any, layout outputLayout) any {
	if s == nil || len(markedTexts(v, nil)) == 0 {
		return v
	}
	if _, isText := v.(string); isText && (layout.raw || layout.join || layout.nul) && !layout.ascii {
		return v
	}
	return replaceTexts(v, func(text string) string {
		if !commandprogram.HoldsSecretMark(text) {
			return text
		}
		return s.marks.Derive(text, func(value string) (string, error) {
			out, err := gojq.MarshalWith(value, gojq.MarshalOptions{ASCII: layout.ascii})
			return strings.TrimSuffix(strings.TrimPrefix(string(out), `"`), `"`), err
		})
	})
}

// markedTexts adds the texts of v that hold a mark.
func markedTexts(v any, texts []string) []string {
	switch v := v.(type) {
	case string:
		if commandprogram.HoldsSecretMark(v) && !slices.Contains(texts, v) {
			texts = append(texts, v)
		}
	case []any:
		for _, item := range v {
			texts = markedTexts(item, texts)
		}
	case *gojq.OrderedObject:
		for _, key := range v.Keys() {
			child, _ := v.Get(key)
			texts = markedTexts(child, texts)
		}
	}
	return texts
}

func replaceTexts(v any, with func(string) string) any {
	switch v := v.(type) {
	case string:
		return with(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = replaceTexts(item, with)
		}
		return out
	case *gojq.OrderedObject:
		out := gojq.NewObject(v.Len())
		for _, key := range v.Keys() {
			child, _ := v.Get(key)
			out.Set(key, replaceTexts(child, with))
		}
		return out
	default:
		return v
	}
}
