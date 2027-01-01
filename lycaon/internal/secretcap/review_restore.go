package secretcap

import (
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/linediff"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

var errHiddenPart = errors.New("the edit changed the text around a " + executionRedaction + " that stands for a hidden part of a secret, so that part cannot be put back")

// RestoreReviewed turns the text a person approved, in which references and
// masks stand for values, back into file content. shown are the texts the
// review was made from, the proposed one last. What the review hid comes back
// at each place that the person left as it was.
func (r *Resolution) RestoreReviewed(approved string, shown ...string) (string, error) {
	if !r.Resolved() {
		return r.Substitute(approved)
	}
	set := r.echoes()
	reviews := make([]review, len(shown))
	for i, text := range slices.Backward(shown) {
		reviews[i] = newReview(text, set.hidden(text))
		if reviews[i].shown == approved {
			return text, nil
		}
	}
	tokens := reviewTokens(approved)
	restored := make([]*string, len(tokens))
	lost := false
	for _, review := range slices.Backward(reviews) {
		lost = review.restore(tokens, restored) || lost
	}
	spellings := hiddenSpellings(reviews)
	var out strings.Builder
	for i, token := range tokens {
		switch {
		case restored[i] != nil:
			token = *restored[i]
		case token == executionRedaction && lost:
			return "", errHiddenPart
		case secretmatch.ContainsReferenceToken(token):
			var err error
			if token, err = r.added(token, spellings[token]); err != nil {
				return "", err
			}
		}
		out.WriteString(token)
	}
	return out.String(), nil
}

// added is the text for a reference that the person put into the review.
func (r *Resolution) added(reference string, spellings []string) (string, error) {
	switch len(spellings) {
	case 0:
		return r.Substitute(reference)
	case 1:
		return spellings[0], nil
	default:
		return "", errSeveralSpelling
	}
}

// review is a text as a person sees it, with what stands at each of its tokens.
type review struct {
	shown  string
	tokens []string
	// hidden is by token the text that the screen hid there.
	hidden map[int]string
	// unclear reports a hidden place that runs into the text beside it.
	unclear bool
}

func newReview(text string, places []hiddenPlace) review {
	v := review{hidden: map[int]string{}}
	byStart := map[int]hiddenPlace{}
	var out strings.Builder
	at := 0
	for _, place := range places {
		out.WriteString(text[at:place.start])
		byStart[out.Len()] = place
		out.WriteString(place.shown)
		at = place.end
	}
	out.WriteString(text[at:])
	v.shown = out.String()
	v.tokens = reviewTokens(v.shown)
	offset := 0
	for i, token := range v.tokens {
		if place, ok := byStart[offset]; ok && place.shown == token {
			v.hidden[i] = text[place.start:place.end]
		}
		offset += len(token)
	}
	v.unclear = len(v.hidden) != len(places)
	return v
}

// restore fills in, for each token of the approved text that the review held at
// the same place, what stands there in the file. It reports a mask whose place
// is gone or not certain.
func (v review) restore(approved []string, restored []*string) (lost bool) {
	pairs := certainPairs(v.tokens, approved)
	lost = v.unclear
	for i, token := range v.tokens {
		text, hidden := v.hidden[i]
		if !hidden {
			text = token
		}
		at, ok := pairs[i]
		if hidden && token == executionRedaction && !ok {
			lost = true
		}
		if ok && restored[at] == nil && (hidden || token == executionRedaction || secretmatch.ContainsReferenceToken(token)) {
			restored[at] = &text
		}
	}
	return lost
}

// certainPairs maps the tokens of before to the same ones of after. A pair that
// depends on the end from which the comparison starts is left out: of two equal
// lines, nothing says which one the person removed. Texts too large to compare
// have no certain pair.
func certainPairs(before, after []string) map[int]int {
	forward, err := linediff.Script(before, after, nil, linediff.MaxCells)
	if err != nil {
		return nil
	}
	reversed := func(tokens []string) []string {
		tokens = slices.Clone(tokens)
		slices.Reverse(tokens)
		return tokens
	}
	backward, err := linediff.Script(reversed(before), reversed(after), nil, linediff.MaxCells)
	if err != nil {
		return nil
	}
	pairs := map[int]int{}
	for _, op := range forward {
		if op.Tag == ' ' {
			pairs[op.Old] = op.New
		}
	}
	certain := map[int]int{}
	for _, op := range backward {
		from, to := len(before)-1-op.Old, len(after)-1-op.New
		if at, ok := pairs[from]; op.Tag == ' ' && ok && at == to {
			certain[from] = to
		}
	}
	return certain
}

// reviewTokens divides a text into references, masks, words and the single
// characters between them.
func reviewTokens(text string) []string {
	var out []string
	for text != "" {
		size := 0
		if n, whole := referenceAt([]byte(text[:min(len(text), len(referenceForm))])); whole {
			size = n
		} else if strings.HasPrefix(text, executionRedaction) {
			size = len(executionRedaction)
		} else if size = strings.IndexFunc(text, notWord); size == 0 {
			_, size = utf8.DecodeRuneInString(text)
		} else if size < 0 {
			size = len(text)
		}
		out = append(out, text[:size])
		text = text[size:]
	}
	return out
}

func notWord(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }

// hiddenSpellings are, by reference, the texts that it replaced in the reviews.
func hiddenSpellings(reviews []review) map[string][]string {
	spellings := map[string][]string{}
	for _, v := range reviews {
		for i, text := range v.hidden {
			if reference := v.tokens[i]; !slices.Contains(spellings[reference], text) {
				spellings[reference] = append(spellings[reference], text)
			}
		}
	}
	return spellings
}
