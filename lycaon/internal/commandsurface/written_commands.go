package commandsurface

import (
	"context"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/pattern"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// WrittenCommands are the simple commands of a program's text, those inside its
// control flow and substitutions included. A word that expands a value stays as
// it is written. unread says that a command was left out because its name is such a
// word or a pattern.
func WrittenCommands(ctx context.Context, text string) (stages []exec.Stage, unread bool, err error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil, false, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil, false, err
	}
	parsed, err := ParseAdmitted(ctx, memory, []byte(text), ParseOptions{SourceName: "written"})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = parsed.Close() }()
	snapshot, err := parsed.SnapshotWithMemory(ctx, memory)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = snapshot.Close() }()
	WalkSimpleCommands(snapshot.Plan.Statements, func(command SimpleCommand) {
		words := make([]string, len(command.Words))
		for i, word := range command.Words {
			written, static, fixed := WrittenWord(word)
			// A name under the home directory is still one name.
			if i == 0 && (!static || !fixed && !strings.HasPrefix(written, "~")) {
				unread = true
				return
			}
			if !static {
				written = text[word.Span.StartByte:word.Span.EndByte]
			}
			words[i] = written
		}
		if len(words) > 0 {
			stages = append(stages, exec.Stage{Name: words[0], Args: words[1:]})
		}
	})
	return stages, unread, nil
}

// WrittenWord is a word's text after quote removal, as expansion removes
// quotes. static is false for a word that expands a value. fixed is false when
// the word can still become other text: it names the home directory or is a
// pathname pattern.
func WrittenWord(word DeferredWord) (text string, static, fixed bool) {
	if _, ok := StaticWordText(word); !ok {
		return "", false, false
	}
	text, fixed = WordText(word, "")
	return text, true, fixed
}

// WordText is a word's text after quote removal, with unknown in the place of
// every value that only the run supplies.
func WordText(word DeferredWord, unknown string) (text string, fixed bool) {
	var b strings.Builder
	fixed = true
	literal := func(value string, quote expand.QuoteContext) {
		expand.RemoveQuotes(value, quote, func(piece string, escaped bool) {
			b.WriteString(piece)
			if quote == expand.UnquotedText && !escaped && pattern.HasMeta(piece, 0) {
				fixed = false
			}
		})
	}
	for i, part := range word.Parts {
		switch part := part.(type) {
		case LiteralPart:
			fixed = fixed && (i > 0 || !strings.HasPrefix(part.Value, "~"))
			literal(part.Value, expand.UnquotedText)
		case SingleQuotedPart:
			b.WriteString(part.Value)
		case DoubleQuotedPart:
			for _, inner := range part.Parts {
				if text, ok := inner.(LiteralPart); ok {
					literal(text.Value, expand.DoubleQuotedText)
				} else {
					b.WriteString(unknown)
				}
			}
		default:
			b.WriteString(unknown)
		}
	}
	return b.String(), fixed
}
