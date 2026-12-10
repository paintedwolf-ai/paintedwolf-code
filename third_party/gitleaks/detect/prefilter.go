package detect

import (
	"math"
	"unicode/utf8"
	"unsafe"

	"github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect/budget"
)

// presentKeywords reports, by prefilter pattern number, which keywords occur
// in the folded text. After normalization the walk charges per folded byte
// and per trie callback, independently of the number of catalog keywords.
func (d *Detector) presentKeywords(raw string, meter *budget.Meter) []bool {
	normalized := foldedPrefilterText(raw, meter)
	meter.Work(int64(len(normalized)))
	meter.Allocate(int64(d.prefilterSize))
	present := make([]bool, d.prefilterSize)
	d.prefilter.Walk(normalized, func(_, _, pattern int64) bool {
		meter.Work(1)
		present[pattern] = true
		return true
	})
	return present
}

// The trie only reads its input. Borrow a canonical fragment, or admit one
// exact-sized buffer, including the replacement rune for each malformed byte.
func foldedPrefilterText(raw string, meter *budget.Meter) []byte {
	meter.Work(int64(len(raw)))
	src := unsafe.Slice(unsafe.StringData(raw), len(raw))
	first := len(src)
	size := 0
	for i := 0; i < len(src); {
		r, width := utf8.DecodeRune(src[i:])
		folded := config.FoldKeywordRune(r)
		size = addFoldWidth(size, utf8.RuneLen(folded), meter)
		if first == len(src) && (r != folded || r == utf8.RuneError && width == 1) {
			first = i
		}
		i += width
	}
	if first == len(src) {
		return src
	}
	meter.Work(int64(len(raw)))
	meter.Allocate(int64(size))
	out := make([]byte, first, size)
	copy(out, src[:first])
	return config.AppendFoldedKeyword(out, src[first:])
}

func addFoldWidth(size, width int, meter *budget.Meter) int {
	if width > math.MaxInt-size {
		meter.Refuse("allocation_bytes", int64(math.MaxInt-size), int64(width))
	}
	return size + width
}

// ruleApplies stops probing at the first present keyword. Rules without a
// gate are always evaluated.
func (d *Detector) ruleApplies(id string, present []bool, meter *budget.Meter) bool {
	meter.Work(1)
	gate := d.ruleGates[id]
	for _, pattern := range gate {
		meter.Work(1)
		if present[pattern] {
			return true
		}
	}
	return len(gate) == 0
}
