package textutil

import (
	"errors"
	"io"
	"math/bits"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/textsearch"
)

func isAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

type trSetError string

func (e trSetError) Error() string { return string(e) }

// trRun is consecutive members of a set: count copies of first, or, when it
// ascends, the count bytes from first upward. A repeat is therefore one run
// whatever its count.
type trRun struct {
	first   byte
	ascends bool
	count   uint64
}

// at is the run's member at an offset below count.
func (r trRun) at(offset uint64) byte {
	if r.ascends {
		return r.first + byte(offset)
	}
	return r.first
}

const trRunBytes = 16

// trSet is one set in order. fill is the run that SET2's [c*] repeats until
// SET2 is as long as SET1, or -1.
type trSet struct {
	runs   []trRun
	length uint64
	fill   int
}

func (s *trSet) add(run trRun) error {
	if run.first >= 0x80 || run.ascends && run.count > 0x80-uint64(run.first) {
		return trSetError("ASCII set members; tr works on bytes")
	}
	length, carry := bits.Add64(s.length, run.count, 0)
	if carry != 0 {
		return trSetError("a set of fewer than 2^64 members")
	}
	s.runs, s.length = append(s.runs, run), length
	return nil
}

// parseTrSet reads escapes, ranges, [:class:], [=c=], [c*n] and [c*] into
// runs, of which there are never more than text has bytes. Bytes outside ASCII
// refuse: their meaning differs between byte and character implementations,
// and this alphabet is bytes.
func parseTrSet(inv *invocation, text string) (trSet, error) {
	set := trSet{fill: -1}
	if err := inv.reserve(trRunBytes * int64(len(text))); err != nil {
		return set, err
	}
	set.runs = make([]trRun, 0, len(text))
	for i := 0; i < len(text); {
		if width, ok, err := set.construct(text[i:]); err != nil {
			return set, err
		} else if ok {
			i += width
			continue
		}
		first, width := trByte(text[i:])
		i += width
		run := trRun{first: first, count: 1}
		if i+1 < len(text) && text[i] == '-' {
			last, width := trByte(text[i+1:])
			if last < first {
				return set, trSetError("ranges in ascending byte order")
			}
			i += 1 + width
			run = trRun{first: first, ascends: true, count: uint64(last-first) + 1}
		}
		if err := set.add(run); err != nil {
			return set, err
		}
	}
	return set, nil
}

// construct adds the bracket construct text starts with and reports its
// width; ok is false when text starts with an ordinary member.
func (s *trSet) construct(text string) (width int, ok bool, err error) {
	if name, ok := trBetween(text, "[:", ":]"); ok && name != "" {
		member, known := textsearch.POSIXClass(name)
		if !known {
			return 0, false, trSetError("a known [:class:]")
		}
		return len(name) + 4, true, s.addMembers(0x80, member)
	}
	if len(text) < 4 || text[0] != '[' {
		return 0, false, nil
	}
	if text[1] == '=' {
		c, w := trByte(text[2:])
		if strings.HasPrefix(text[2+w:], "=]") {
			return 4 + w, true, s.add(trRun{first: c, count: 1})
		}
		return 0, false, nil
	}
	c, w := trByte(text[1:])
	repeat, ok := trBetween(text[1+w:], "*", "]")
	if !ok {
		return 0, false, nil
	}
	count, err := trRepeat(repeat)
	if err != nil {
		return 0, false, err
	}
	if count == 0 {
		if s.fill >= 0 {
			return 0, false, trSetError("at most one [c*] fill")
		}
		s.fill = len(s.runs)
	}
	return 1 + w + len(repeat) + 2, true, s.add(trRun{first: c, count: count})
}

// addMembers adds the bytes below limit that belong, in ascending order.
func (s *trSet) addMembers(limit int, belongs func(byte) bool) error {
	for c := 0; c < limit; c++ {
		if !belongs(byte(c)) {
			continue
		}
		first := c
		for c+1 < limit && belongs(byte(c+1)) {
			c++
		}
		if err := s.add(trRun{first: byte(first), ascends: true, count: uint64(c-first) + 1}); err != nil {
			return err
		}
	}
	return nil
}

// trBetween is the text between an opening prefix and the next closing mark.
func trBetween(text, opening, closing string) (string, bool) {
	rest, ok := strings.CutPrefix(text, opening)
	if !ok {
		return "", false
	}
	inside, _, ok := strings.Cut(rest, closing)
	return inside, ok
}

// trRepeat reads the n of [c*n]: octal after a leading zero, and 0, like no
// number at all, for a fill.
func trRepeat(text string) (uint64, error) {
	if text == "" {
		return 0, nil
	}
	digits := strings.TrimPrefix(strings.TrimLeft(text, " \t\n\v\f\r"), "+")
	base := 10
	if strings.HasPrefix(digits, "0") {
		base = 8
	}
	count, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		return 0, trSetError("a repeat count n from 0 in [c*n]")
	}
	return count, nil
}

// trByte reads one possibly escaped byte and its width in text.
func trByte(text string) (byte, int) {
	if text[0] != '\\' || len(text) == 1 {
		return text[0], 1
	}
	e := text[1]
	if b, ok := trEscapes[e]; ok {
		return b, 2
	}
	if e >= '0' && e <= '7' {
		value, n := digits(text[1:], 8, 3)
		return byte(value), n + 1
	}
	return e, 2
}

var trEscapes = map[byte]byte{'n': '\n', 't': '\t', 'r': '\r', 'a': '\a', 'b': '\b', 'f': '\f', 'v': '\v'}

// runTr translates, deletes and squeezes bytes of standard input. -c
// complements SET1 in byte order; a short SET2 is padded with its last byte
// unless -t truncates SET1; -s squeezes the last set given.
func runTr(inv *invocation) error {
	operands := inv.operands()
	del, squeeze := inv.flag("-d"), inv.flag("-s")
	switch {
	case len(operands) == 0:
		return inv.usage(inv.commandWord(), "SET1")
	case len(operands) > 2:
		return inv.usage(operands[2], "at most SET1 and SET2")
	case len(operands) == 1 && !del && !squeeze:
		return inv.usage(operands[0], "SET2 to translate into")
	case len(operands) == 2 && del && !squeeze:
		return inv.usage(operands[1], "no SET2 with -d unless -s")
	}
	sets := make([]trSet, len(operands))
	for i, operand := range operands {
		set, err := parseTrSet(inv, operand.Value)
		if err == nil && set.fill >= 0 && i == 0 {
			err = trSetError("[c*] only in SET2")
		}
		var invalid trSetError
		if errors.As(err, &invalid) {
			return inv.usage(operand, invalid.Error())
		}
		if err != nil {
			return err
		}
		sets[i] = set
	}
	if inv.flag("-c") {
		sets[0] = sets[0].complement()
	}
	if len(sets) == 2 && sets[1].fill >= 0 && sets[0].length > sets[1].length {
		sets[1].runs[sets[1].fill].count = sets[0].length - sets[1].length
		sets[1].length = sets[0].length
	}
	var deleted, squeezed [256]bool
	var mapping [256]byte
	for c := range mapping {
		mapping[c] = byte(c)
	}
	if len(sets) == 2 && !del {
		if sets[1].length == 0 {
			return inv.usage(operands[1], "a nonempty SET2")
		}
		sets[0].translate(sets[1], inv.flag("-t"), &mapping)
	}
	if del {
		sets[0].mark(&deleted)
	}
	if squeeze {
		sets[len(sets)-1].mark(&squeezed)
	}
	return transformBytes(inv, func(in []byte, out []byte, last *int) []byte {
		for _, c := range in {
			if deleted[c] {
				continue
			}
			c = mapping[c]
			if squeezed[c] && *last == int(c) {
				continue
			}
			*last = int(c)
			out = append(out, c)
		}
		return out
	})
}

// mark records every byte the set holds.
func (s trSet) mark(members *[256]bool) {
	for _, run := range s.runs {
		for offset := range min(run.count, 256) {
			members[run.at(offset)] = true
		}
	}
}

// complement is every byte outside the set, in ascending order.
func (s trSet) complement() trSet {
	var members [256]bool
	s.mark(&members)
	out := trSet{fill: -1}
	for c := 0; c < len(members); c++ {
		first := c
		for c < len(members) && !members[c] {
			c++
		}
		if c > first {
			out.runs = append(out.runs, trRun{first: byte(first), ascends: true, count: uint64(c - first)})
			out.length += uint64(c - first)
		}
	}
	return out
}

// translate maps each member of the set to the member of to at its position,
// or to the last one when to is shorter; with truncate, positions beyond to
// map nothing. The last position of a repeated member decides.
func (s trSet) translate(to trSet, truncate bool, mapping *[256]byte) {
	target, before := 0, uint64(0)
	member := func(position uint64) byte {
		position = min(position, to.length-1)
		for position-before >= to.runs[target].count {
			before += to.runs[target].count
			target++
		}
		return to.runs[target].at(position - before)
	}
	limit := s.length
	if truncate {
		limit = min(limit, to.length)
	}
	start := uint64(0)
	for _, run := range s.runs {
		if start >= limit {
			return
		}
		count := min(run.count, limit-start)
		if run.ascends {
			for offset := range count {
				mapping[run.at(offset)] = member(start + offset)
			}
		} else if count > 0 {
			mapping[run.first] = member(start + count - 1)
		}
		start += run.count
	}
}

// transformBytes streams standard input through a byte transform in bounded chunks.
func transformBytes(inv *invocation, transform func(in, out []byte, last *int) []byte) error {
	const chunk = 32 << 10
	if err := inv.reserve(2 * chunk); err != nil {
		return err
	}
	in, out := make([]byte, chunk), make([]byte, 0, chunk)
	last := -1
	for {
		n, err := inv.streams.Input.Read(in)
		if n > 0 {
			out = transform(in[:n], out[:0], &last)
			if _, writeErr := inv.out.Write(out); writeErr != nil {
				return writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := inv.ctx.Err(); err != nil {
			return err
		}
	}
}
