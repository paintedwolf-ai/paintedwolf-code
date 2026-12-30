package commandprogram

import (
	"errors"
	"slices"
	"strings"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// fzfOptions binds every word with the pinned fzf's own parser, which decides
// how many words each option takes. The catalog declares which of its options
// this host carries out.
func (b *argvBinding) fzfOptions() error {
	parsed, err := fzf.ParseHostOptions(b.argv[1:].Values(), nil, nil, false)
	if err != nil {
		word := b.argv[0]
		var refused *fzf.HostOptionError
		if errors.As(err, &refused) && refused.Word >= 0 {
			word = b.argv[refused.Word+1]
			if refused.Unknown && strings.ContainsAny(word.Value[:min(1, len(word.Value))], "-+") {
				return b.fail(policycode.CommandOptionUnsupported, word, b.spec.Argv)
			}
		}
		return b.fail(policycode.CommandOperandInvalid, word, err.Error())
	}
	b.bound.Help = parsed.Help
	for i, option := range parsed.Words {
		first, end := option.Index+1, len(b.argv)
		if i+1 < len(parsed.Words) {
			end = parsed.Words[i+1].Index + 1
		}
		b.words, b.index = WordSpan{First: first}, end
		word := b.argv[first]
		if option.Name == "--" {
			b.bound.EndOfOptions = true
			continue
		}
		spelling, values := fzfSpelling(option), Fields{}
		switch {
		case option.Attached != nil:
			values = append(values, word.SliceFrom(len(option.Name)+1))
		case len(spelling) < len(option.Name):
			values = append(values, word.SliceFrom(len(spelling)))
		}
		values = append(values, b.argv[first+1:end]...)
		form, declared := b.exact(spelling, "")
		if !declared {
			return b.fail(policycode.CommandOptionUnsupported, word, b.spec.Argv)
		}
		b.record(form, spelling, word, values, "")
	}
	return nil
}

// fzfSpelling is the option itself: a short one can carry its value.
func fzfSpelling(option fzf.HostOptionWord) string {
	if len(option.Name) > 2 && !strings.HasPrefix(option.Name, "--") {
		return option.Name[:2]
	}
	return option.Name
}

// RefuseUndeclaredFzf names the first option of argv or of the defaults that
// the catalog does not declare, so none is ignored.
func RefuseUndeclaredFzf(parsed *fzf.HostOptions) error {
	spec, err := toolcontract.CatalogCommand("fzf")
	if err != nil {
		return err
	}
	declared := toolcontract.CommandSpellings(spec)
	for _, option := range slices.Concat(parsed.Defaults, parsed.Words) {
		spelling := fzfSpelling(option)
		if spelling != "--" && !slices.Contains(declared, spelling) {
			return &ArgvError{Code: policycode.CommandOptionUnsupported, Command: spec.Name, Word: spelling, Expected: spec.Argv}
		}
	}
	return nil
}

// FzfWords spells the options of a bound fzf command as an argv fzf's parser
// reads the same way.
func FzfWords(bound BoundArgv) []string {
	words := []string{bound.Command}
	for _, item := range bound.Items {
		if item.Option == nil {
			continue
		}
		spelling, values := item.Option.Spelling, slices.Clone(item.Option.Values.Values())
		if len(values) > 0 && strings.HasPrefix(spelling, "--") {
			spelling, values = spelling+"="+values[0], values[1:]
		} else if len(values) > 0 && values[0] != "" {
			spelling, values = spelling+values[0], values[1:]
		}
		words = append(append(words, spelling), values...)
	}
	return words
}
