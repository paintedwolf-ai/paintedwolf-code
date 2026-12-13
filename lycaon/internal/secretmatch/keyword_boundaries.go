package secretmatch

import (
	"maps"
	"regexp/syntax"
	"slices"
	"unicode/utf8"

	gconfig "github.com/zricethezav/gitleaks/v8/config"
)

// edges[w] holds the first (or last) w folded runes of every possible match.
// A shorter member is a complete match. A nil set is unknown at that width.
type edges [keywordMinRunes + 1][]string

type boundaryShape struct {
	prefix, suffix edges
	gate           []string
}

func literalBoundary(text string) boundaryShape {
	runes := []rune(text)
	var b boundaryShape
	for w := 1; w <= keywordMinRunes; w++ {
		n := min(w, len(runes))
		b.prefix[w] = []string{string(runes[:n])}
		b.suffix[w] = []string{string(runes[len(runes)-n:])}
	}
	b.consider(b.prefix[keywordMinRunes])
	return b
}

func (b *boundaryShape) consider(set []string) {
	if betterKeywordSet(set, b.gate) {
		b.gate = set
	}
}

func keywordBoundaries(re *syntax.Regexp) boundaryShape {
	switch re.Op {
	case syntax.OpLiteral:
		return literalBoundary(gconfig.FoldKeyword(string(re.Rune)))
	case syntax.OpCharClass:
		set := map[string]struct{}{}
		for i := 0; i < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				set[string(gconfig.FoldKeywordRune(r))] = struct{}{}
				if len(set) > keywordSetMaxMembers {
					return boundaryShape{}
				}
			}
		}
		members := slices.Sorted(maps.Keys(set))
		var e edges
		for w := 1; w <= keywordMinRunes; w++ {
			e[w] = members
		}
		return boundaryShape{prefix: e, suffix: e}
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText,
		syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return literalBoundary("")
	case syntax.OpCapture:
		return keywordBoundaries(re.Sub[0])
	case syntax.OpConcat:
		return sequenceBoundaries(re.Sub)
	case syntax.OpAlternate:
		b := keywordBoundaries(re.Sub[0])
		for _, sub := range re.Sub[1:] {
			b = unionBoundaries(b, keywordBoundaries(sub))
		}
		return b
	case syntax.OpQuest:
		return unionBoundaries(literalBoundary(""), keywordBoundaries(re.Sub[0]))
	case syntax.OpStar:
		return repeatBoundaries(keywordBoundaries(re.Sub[0]), 0, -1)
	case syntax.OpPlus:
		return repeatBoundaries(keywordBoundaries(re.Sub[0]), 1, -1)
	case syntax.OpRepeat:
		return repeatBoundaries(keywordBoundaries(re.Sub[0]), re.Min, re.Max)
	default:
		return boundaryShape{}
	}
}

// At each seam, meet the entire left suffix with the entire right prefix.
// This retains a gate across nullable children even between two broad classes.
func sequenceBoundaries(subs []*syntax.Regexp) boundaryShape {
	children := make([]boundaryShape, len(subs))
	prefixes := make([]edges, len(subs))
	for i := len(subs) - 1; i >= 0; i-- {
		children[i] = keywordBoundaries(subs[i])
		prefixes[i] = children[i].prefix
		if i+1 < len(subs) {
			for w := 1; w <= keywordMinRunes; w++ {
				prefixes[i][w] = extendEdge(prefixes[i][w], prefixes[i+1], w, false)
			}
		}
	}
	out := children[0]
	for i := 1; i < len(subs); i++ {
		out.considerSeam(out.suffix, prefixes[i])
		out = concatBoundaries(out, children[i])
	}
	return out
}

func repeatBoundaries(child boundaryShape, lo, hi int) boundaryShape {
	// At most w nonempty copies can contribute to a boundary of width w.
	// Nullable copies can be inserted or removed without changing that edge.
	if hi < 0 {
		hi = keywordMinRunes
	}
	lo, hi = min(lo, keywordMinRunes), min(hi, keywordMinRunes)
	power := literalBoundary("")
	for range lo {
		power = concatBoundaries(power, child)
	}
	result := power
	for i := lo; i < hi; i++ {
		power = concatBoundaries(power, child)
		result = unionBoundaries(result, power)
	}
	return result
}

func unionBoundaries(a, b boundaryShape) boundaryShape {
	var out boundaryShape
	for w := 1; w <= keywordMinRunes; w++ {
		out.prefix[w] = unionEdges(a.prefix[w], b.prefix[w])
		out.suffix[w] = unionEdges(a.suffix[w], b.suffix[w])
	}
	out.consider(unionEdges(a.gate, b.gate))
	out.consider(out.prefix[keywordMinRunes])
	out.consider(out.suffix[keywordMinRunes])
	return out
}

func unionEdges(a, b []string) []string {
	if a == nil || b == nil {
		return nil
	}
	set := map[string]struct{}{}
	for _, members := range [][]string{a, b} {
		for _, s := range members {
			set[s] = struct{}{}
			if len(set) > keywordSetMaxMembers {
				return nil
			}
		}
	}
	return slices.Sorted(maps.Keys(set))
}

func concatBoundaries(a, b boundaryShape) boundaryShape {
	var out boundaryShape
	for w := 1; w <= keywordMinRunes; w++ {
		out.prefix[w] = extendEdge(a.prefix[w], b.prefix, w, false)
		out.suffix[w] = extendEdge(b.suffix[w], a.suffix, w, true)
	}
	out.consider(a.gate)
	out.consider(b.gate)
	out.consider(out.prefix[keywordMinRunes])
	out.consider(out.suffix[keywordMinRunes])
	out.considerSeam(a.suffix, b.prefix)
	return out
}

func (b *boundaryShape) considerSeam(suffix, prefix edges) {
	for left := 1; left < keywordMinRunes; left++ {
		b.consider(extendEdge(suffix[left], prefix, keywordMinRunes, false))
	}
}

// Complete each short member using precisely its missing width. Reversing the
// concatenation order applies the same operation to suffixes.
func extendEdge(outer []string, inner edges, width int, suffix bool) []string {
	set := map[string]struct{}{}
	for _, s := range outer {
		missing := width - utf8.RuneCountInString(s)
		if missing == 0 {
			set[s] = struct{}{}
		} else {
			if inner[missing] == nil {
				return nil
			}
			for _, rest := range inner[missing] {
				member := s + rest
				if suffix {
					member = rest + s
				}
				set[member] = struct{}{}
				if len(set) > keywordSetMaxMembers {
					return nil
				}
			}
		}
		if len(set) > keywordSetMaxMembers {
			return nil
		}
	}
	return slices.Sorted(maps.Keys(set))
}
