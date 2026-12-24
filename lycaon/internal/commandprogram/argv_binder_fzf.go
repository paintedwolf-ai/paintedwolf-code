package commandprogram

import (
	"errors"
	"slices"
	"strings"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// fzfOptions binds every word with the pinned fzf's own parser. An option the
// catalog declares keeps its declared key and value role; the parser decides
// which other options exist and how many words each takes.
func (b *argvBinding) fzfOptions() error {
	parsed, err := fzf.ParseHostOptions(b.argv[1:].Values(), nil, nil, false)
	if err != nil {
		word := b.argv[0]
		var refused *fzf.HostOptionError
		if errors.As(err, &refused) && refused.Word >= 0 {
			word = b.argv[refused.Word+1]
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
		spelling, values := option.Name, Fields{}
		switch {
		case option.Attached != nil:
			values = append(values, word.SliceFrom(len(option.Name)+1))
		case len(spelling) > 2 && !strings.HasPrefix(spelling, "--"):
			spelling = spelling[:2]
			values = append(values, word.SliceFrom(2))
		}
		values = append(values, b.argv[first+1:end]...)
		form, declared := b.exact(spelling, "")
		if !declared {
			form = toolcontract.OptionForm{Spellings: []string{spelling}}
		}
		b.record(form, spelling, word, values, "")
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
