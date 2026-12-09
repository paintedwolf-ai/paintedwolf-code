package secretmatch

import (
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	gconfig "github.com/zricethezav/gitleaks/v8/config"
)

const (
	// keywordSetMaxMembers bounds exact sets and selected keyword sets.
	keywordSetMaxMembers = 64
	// keywordClassMaxRunes bounds the classes enumerated as exact sets.
	keywordClassMaxRunes = 16
	// keywordMinRunes is the shortest member a selected keyword set may have.
	keywordMinRunes = 3
)

// keywordShape holds what every match of one regex node is known to be, in
// folded form (gconfig.FoldKeyword):
//   - exact: equals a member; nil when unbounded. May contain "".
//   - prefix: starts with a member; {""} at worst, never nil.
//   - contains: contains a member; nil when none is known.
type keywordShape struct {
	exact, prefix, contains []string
}

var anyText = []string{""}

// derivedKeywords returns a keyword set that every match of pattern contains
// after folding, or nil when the pattern has no selective sound set. Gitleaks
// runs a rule when any of its keywords is present, so a sound set never hides
// a match.
func derivedKeywords(pattern string) []string {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	return withoutContainingMembers(selectKeywordSet(shapeOf(re.Simplify())))
}

func shapeOf(re *syntax.Regexp) keywordShape {
	switch re.Op {
	case syntax.OpLiteral:
		runes := make([]keywordShape, len(re.Rune))
		for i, r := range re.Rune {
			images := foldImages(r, re.Flags&syntax.FoldCase != 0)
			runes[i] = keywordShape{exact: images, prefix: images}
		}
		return concatShape(runes)
	case syntax.OpCharClass:
		return classShape(re.Rune)
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return keywordShape{exact: anyText, prefix: anyText}
	case syntax.OpCapture:
		return shapeOf(re.Sub[0])
	case syntax.OpQuest:
		child := shapeOf(re.Sub[0])
		out := keywordShape{prefix: anyText}
		if len(child.prefix) < keywordSetMaxMembers {
			out.prefix = sortedUnique(append(slices.Clone(child.prefix), ""))
		}
		if child.exact != nil && len(child.exact) < keywordSetMaxMembers {
			out.exact = sortedUnique(append(slices.Clone(child.exact), ""))
		}
		return out
	case syntax.OpPlus:
		return repeatedShape(shapeOf(re.Sub[0]))
	case syntax.OpRepeat:
		if re.Min == 0 {
			return keywordShape{prefix: anyText}
		}
		child := shapeOf(re.Sub[0])
		if re.Min == 1 && re.Max == 1 {
			return child
		}
		return repeatedShape(child)
	case syntax.OpConcat:
		children := make([]keywordShape, len(re.Sub))
		for i, sub := range re.Sub {
			children[i] = shapeOf(sub)
		}
		return concatShape(children)
	case syntax.OpAlternate:
		return alternateShape(re.Sub)
	default:
		// Stars, any-char and anything else: a match may start anywhere.
		return keywordShape{prefix: anyText}
	}
}

// foldImages returns the folded forms r can match as: itself, or with
// FoldCase every member of its simple fold orbit.
func foldImages(r rune, foldCase bool) []string {
	images := []string{gconfig.FoldKeyword(string(r))}
	if foldCase {
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			images = append(images, gconfig.FoldKeyword(string(f)))
		}
	}
	return sortedUnique(images)
}

// classShape enumerates small classes; a parsed (?i) class already lists
// every case it matches.
func classShape(ranges []rune) keywordShape {
	count := 0
	for i := 0; i+1 < len(ranges); i += 2 {
		count += int(ranges[i+1]-ranges[i]) + 1
		if count > keywordClassMaxRunes {
			return keywordShape{prefix: anyText}
		}
	}
	if count == 0 {
		return keywordShape{prefix: anyText}
	}
	var members []string
	for i := 0; i+1 < len(ranges); i += 2 {
		for r := ranges[i]; r <= ranges[i+1]; r++ {
			members = append(members, gconfig.FoldKeyword(string(r)))
		}
	}
	members = sortedUnique(members)
	return keywordShape{exact: members, prefix: members}
}

// repeatedShape describes one or more repetitions of child: every match
// starts with child's prefix and contains a whole child match.
func repeatedShape(child keywordShape) keywordShape {
	return keywordShape{prefix: child.prefix, contains: selectKeywordSet(child)}
}

// concatShape multiplies runs of exact children. A run that grows past the
// member bound is closed: it still prefixes or is contained in every match.
func concatShape(children []keywordShape) keywordShape {
	run := anyText
	allExact := true
	var prefix, contains []string
	prefixKnown := false
	consider := func(candidate []string) {
		if betterKeywordSet(candidate, contains) {
			contains = candidate
		}
	}
	closePrefix := func(set []string) {
		if !prefixKnown {
			prefix, prefixKnown = set, true
		}
	}
	for _, child := range children {
		consider(child.contains)
		if child.exact != nil {
			if product := crossProduct(run, child.exact); len(product) <= keywordSetMaxMembers {
				run = product
				continue
			}
			consider(run)
			closePrefix(run)
			allExact = false
			run = child.exact
			continue
		}
		allExact = false
		extended := crossProduct(run, child.prefix)
		if len(extended) > keywordSetMaxMembers {
			extended = run
		}
		consider(extended)
		closePrefix(extended)
		run = anyText
	}
	consider(run)
	closePrefix(run)
	if allExact {
		return keywordShape{exact: run, prefix: run, contains: contains}
	}
	return keywordShape{prefix: prefix, contains: contains}
}

func alternateShape(branches []*syntax.Regexp) keywordShape {
	var exact, prefix, contains []string
	exactKnown, containsKnown := true, true
	for _, branch := range branches {
		shape := shapeOf(branch)
		if shape.exact == nil {
			exactKnown = false
		} else {
			exact = append(exact, shape.exact...)
		}
		if best := selectKeywordSet(shape); best == nil {
			containsKnown = false
		} else {
			contains = append(contains, best...)
		}
		prefix = append(prefix, shape.prefix...)
	}
	out := keywordShape{prefix: anyText}
	if prefix = sortedUnique(prefix); len(prefix) <= keywordSetMaxMembers {
		out.prefix = prefix
	}
	if exact = sortedUnique(exact); exactKnown && len(exact) <= keywordSetMaxMembers {
		out.exact = exact
	}
	if containsKnown {
		out.contains = sortedUnique(contains)
	}
	return out
}

// selectKeywordSet returns the best selective set the shape offers, or nil.
func selectKeywordSet(shape keywordShape) []string {
	var best []string
	for _, candidate := range [][]string{shape.exact, shape.contains, shape.prefix} {
		if betterKeywordSet(candidate, best) {
			best = candidate
		}
	}
	return best
}

// betterKeywordSet prefers a selective set with the longer shortest member,
// then the one with fewer members.
func betterKeywordSet(candidate, current []string) bool {
	if !selectiveKeywordSet(candidate) {
		return false
	}
	if !selectiveKeywordSet(current) {
		return true
	}
	if a, b := shortestMemberRunes(candidate), shortestMemberRunes(current); a != b {
		return a > b
	}
	return len(candidate) < len(current)
}

func selectiveKeywordSet(set []string) bool {
	return len(set) > 0 && len(set) <= keywordSetMaxMembers && shortestMemberRunes(set) >= keywordMinRunes
}

func shortestMemberRunes(set []string) int {
	shortest := -1
	for _, member := range set {
		if n := utf8.RuneCountInString(member); shortest < 0 || n < shortest {
			shortest = n
		}
	}
	return shortest
}

// withoutContainingMembers drops each member that contains another member:
// any text containing it contains the shorter one too.
func withoutContainingMembers(set []string) []string {
	var out []string
	for _, member := range set {
		redundant := false
		for _, other := range set {
			if other != member && strings.Contains(member, other) {
				redundant = true
				break
			}
		}
		if !redundant {
			out = append(out, member)
		}
	}
	return out
}

func crossProduct(left, right []string) []string {
	out := make([]string, 0, len(left)*len(right))
	for _, l := range left {
		for _, r := range right {
			out = append(out, l+r)
		}
	}
	return sortedUnique(out)
}

func sortedUnique(set []string) []string {
	slices.Sort(set)
	return slices.Compact(set)
}
