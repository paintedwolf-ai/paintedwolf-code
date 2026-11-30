package nativegen

import (
	"strings"
	"unicode"
)

// The guard checks ordinary visible prose in 32-token strides. Four or more
// exact repeats of a cycle of at most 128 tokens must fill the entire window.
const repetitionWindow = 512

type proseSample struct {
	token uint32
	text  string
}

type proseRepetition struct {
	samples  [repetitionWindow]proseSample
	count    int
	fence    string
	lineHead string
	longLine bool
}

func (r *proseRepetition) repeated(token *uint32, visible string) bool {
	if token == nil || *token < 107 {
		r.count = 0
		return false
	}
	if r.inSourceBlock(visible) {
		r.count = 0
		return false
	}
	if visible == "" {
		return false
	}
	r.samples[r.count%repetitionWindow] = proseSample{*token, visible}
	r.count++
	if r.count < repetitionWindow || r.count%32 != 0 {
		return false
	}
	for period := 1; period <= repetitionWindow/4; period++ {
		if r.hasPeriod(period) {
			var cycle strings.Builder
			for i := r.count - period; i < r.count; i++ {
				cycle.WriteString(r.samples[i%repetitionWindow].text)
			}
			return naturalProse(cycle.String())
		}
	}
	return false
}

func (r *proseRepetition) hasPeriod(period int) bool {
	for i := r.count - repetitionWindow + period; i < r.count; i++ {
		if r.samples[i%repetitionWindow].token != r.samples[(i-period)%repetitionWindow].token {
			return false
		}
	}
	return true
}

// Preserve fenced and indented source even when the tokenizer splits the fence.
func (r *proseRepetition) inSourceBlock(text string) bool {
	source := r.fence != ""
	for _, c := range text {
		if c == '\n' {
			head := strings.TrimLeft(r.lineHead, " ")
			if r.fence != "" {
				// A closing fence has at least the opening length and no info string.
				tail := strings.TrimRight(head, " \t\r")
				if !r.longLine && strings.HasPrefix(tail, r.fence) && strings.Trim(tail, r.fence[:1]) == "" {
					r.fence = ""
				}
			} else if strings.HasPrefix(head, "```") || strings.HasPrefix(head, "~~~") {
				count := len(head) - len(strings.TrimLeft(head, head[:1]))
				r.fence = head[:count]
				source = true
			}
			r.lineHead, r.longLine = "", false
			continue
		}
		if len(r.lineHead) < 64 {
			r.lineHead += string(c)
		} else {
			r.longLine = true
		}
		head := strings.TrimLeft(r.lineHead, " ")
		if strings.HasPrefix(head, "```") || strings.HasPrefix(head, "~~~") ||
			strings.HasPrefix(r.lineHead, "    ") || strings.HasPrefix(r.lineHead, "\t") {
			source = true
		}
	}
	return source || r.fence != ""
}

func naturalProse(cycle string) bool {
	if strings.ContainsAny(cycle, "{}[]();=<>`\\#") || strings.Contains(cycle, "//") {
		return false
	}
	words := strings.FieldsFunc(cycle, func(r rune) bool { return !unicode.IsLetter(r) })
	if len(words) > 1 {
		return true
	}
	for _, r := range cycle {
		if unicode.In(r, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana, unicode.Thai) {
			return true
		}
	}
	return false
}
