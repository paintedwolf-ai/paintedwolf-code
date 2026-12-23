package commandprogram

import (
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// WordSpan locates a bound item in its argv: the words First to End, or, for a
// letter in a short-option cluster, bytes from to to of the word First with
// any separate values after it.
type WordSpan struct {
	First, End int
	from, to   int
}

// letter narrows the span to the option letter at offset in a cluster; a
// letter taking a value owns the rest of the word.
func (s *WordSpan) letter(word string, offset int, takesValue bool) {
	s.from, s.to = offset, offset+1
	if takesValue {
		s.to = len(word)
	}
}

// remove deletes the span from argv.
func (s WordSpan) remove(argv []string) []string {
	first := s.First
	if s.to != 0 {
		if rest := argv[first][:s.from] + argv[first][s.to:]; rest != "-" {
			argv[first] = rest
			first++
		}
	}
	return slices.Delete(argv, first, s.End)
}

// DropOptions removes every bound option with one of keys. It reports false
// when none is bound or the result would bind anything else differently.
func DropOptions(spec toolcontract.CommandSpecification, argv, keys []string) ([]string, bool) {
	bound, err := bindWords(spec, argv)
	if err != nil {
		return nil, false
	}
	if !binds(bound, keys) {
		return nil, false
	}
	edited := slices.Clone(argv)
	for _, item := range slices.Backward(bound.Items) {
		if optionIn(item, keys) {
			edited = item.Words.remove(edited)
		}
	}
	return edited, sameInvocation(spec, bound, edited, keys)
}

// AddOption puts a flag where the command's own options start, before any
// operand or end of options. It reports false when the option is already bound
// or the result would bind anything else differently.
func AddOption(spec toolcontract.CommandSpecification, argv []string, option string) ([]string, bool) {
	bound, err := bindWords(spec, argv)
	if err != nil {
		return nil, false
	}
	b := argvBinding{spec: spec}
	form, ok := b.exact(option, "")
	if !ok || form.Arity != 0 {
		return nil, false
	}
	keys := form.Spellings[:1]
	if binds(bound, keys) {
		return nil, false
	}
	edited := slices.Insert(slices.Clone(argv), bound.optionsStart, option)
	return edited, sameInvocation(spec, bound, edited, keys)
}

func bindWords(spec toolcontract.CommandSpecification, argv []string) (BoundArgv, error) {
	fields := make(Fields, len(argv))
	for i, word := range argv {
		fields[i] = Field{Value: word}
	}
	return CatalogBinder{}.Bind(spec, fields)
}

func binds(bound BoundArgv, keys []string) bool {
	return slices.ContainsFunc(bound.Items, func(item BoundItem) bool { return optionIn(item, keys) })
}

func optionIn(item BoundItem, keys []string) bool {
	return item.Option != nil && item.Option.Scope != "global" && slices.Contains(keys, item.Option.Key)
}

// sameInvocation reports whether edited binds everything original did, in
// order, apart from the edited options.
func sameInvocation(spec toolcontract.CommandSpecification, original BoundArgv, edited, keys []string) bool {
	bound, err := bindWords(spec, edited)
	if err != nil {
		return false
	}
	unedited := func(items []BoundItem) []BoundItem {
		return slices.DeleteFunc(slices.Clone(items), func(item BoundItem) bool { return optionIn(item, keys) })
	}
	return slices.EqualFunc(unedited(original.Items), unedited(bound.Items), sameItem)
}

func sameItem(a, b BoundItem) bool {
	if a.Option == nil || b.Option == nil {
		return a.Option == nil && b.Option == nil && a.Operand.Value == b.Operand.Value
	}
	return a.Option.Key == b.Option.Key && a.Option.Scope == b.Option.Scope &&
		a.Option.Terminator == b.Option.Terminator && slices.Equal(a.Option.Values.Values(), b.Option.Values.Values())
}
