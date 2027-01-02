package pythondocuments

import (
	"unicode"
	"unicode/utf8"
)

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

// LineHash computes the FNV-64a hash used by ReadLineFilter.
func LineHash(s string) uint64 {
	h := fnvOffset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

// HasLetterOrDigit reports whether s contains at least one Unicode letter or digit.
func HasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// ReadLineFilter is a compact, fixed-size streaming Bloom filter of whole-line
// hashes built as bytes are delivered to Python via GuestFile.Read. It lets
// the host skip files that have no line shown in the tool result without
// re-reading or re-hashing them.
type ReadLineFilter struct {
	exact     [16]uint64
	hasLines  bool
	populated bool

	// Streaming line state across Read() calls.
	nextOffset int64
	inLine     bool
	pendingCR  bool
	lineHash   uint64
	hasAlnum   bool
	utf8Buf    [4]byte
	utf8Len    uint8
}

// Feed incorporates bytes delivered to the guest at byte offset start.
func (f *ReadLineFilter) Feed(start int64, data []byte) {
	if len(data) == 0 {
		return
	}
	f.populated = true
	if !f.inLine && f.lineHash == 0 {
		f.lineHash = fnvOffset64
		f.nextOffset = start
	} else if start != f.nextOffset {
		f.finishLine()
		f.nextOffset = start
	}
	for _, b := range data {
		if b == '\n' {
			f.pendingCR = false
			f.finishLine()
			continue
		}
		if b == '\r' {
			if f.pendingCR {
				f.feedByte('\r')
			}
			f.pendingCR = true
			f.inLine = true
			continue
		}
		if f.pendingCR {
			f.pendingCR = false
			f.feedByte('\r')
		}
		f.feedByte(b)
	}
	f.nextOffset = start + int64(len(data))
}

func (f *ReadLineFilter) feedByte(b byte) {
	f.inLine = true
	f.lineHash ^= uint64(b)
	f.lineHash *= fnvPrime64
	if f.hasAlnum {
		return
	}
	if b < utf8.RuneSelf {
		f.utf8Len = 0
		if isASCIIAlnum(b) {
			f.hasAlnum = true
		}
		return
	}
	if f.utf8Len == uint8(len(f.utf8Buf)) {
		f.utf8Len = 0
	}
	f.utf8Buf[f.utf8Len] = b
	f.utf8Len++
	if utf8.FullRune(f.utf8Buf[:f.utf8Len]) {
		r, _ := utf8.DecodeRune(f.utf8Buf[:f.utf8Len])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			f.hasAlnum = true
		}
		f.utf8Len = 0
	}
}

func (f *ReadLineFilter) finishLine() {
	if f.inLine && f.hasAlnum {
		bloomSet(&f.exact, f.lineHash)
		f.hasLines = true
	}
	f.inLine = false
	f.pendingCR = false
	f.lineHash = fnvOffset64
	f.hasAlnum = false
	f.utf8Len = 0
}

// Snapshot returns a finalized copy of f with any trailing unterminated line flushed.
func (f ReadLineFilter) Snapshot() ReadLineFilter {
	cp := f
	cp.finishLine()
	return cp
}

// Populated reports whether any delivered bytes were fed into f.
func (f ReadLineFilter) Populated() bool { return f.populated }

// Empty reports whether f recorded no line containing a letter or digit.
func (f ReadLineFilter) Empty() bool { return !f.hasLines }

// Merge folds another finalized ReadLineFilter into f.
func (f *ReadLineFilter) Merge(other ReadLineFilter) {
	other = other.Snapshot()
	if !other.populated {
		return
	}
	f.populated = true
	for i := range f.exact {
		f.exact[i] |= other.exact[i]
	}
	f.hasLines = f.hasLines || other.hasLines
}

// MayMatch reports whether any whole-line hash in hashes hits f.
func (f ReadLineFilter) MayMatch(hashes []uint64) bool {
	if f.Empty() {
		return false
	}
	for _, h := range hashes {
		if bloomHas(&f.exact, h) {
			return true
		}
	}
	return false
}

func bloomSet(b *[16]uint64, h uint64) {
	b1 := h & 1023
	b2 := (h >> 10) & 1023
	b3 := (h >> 20) & 1023
	b[b1>>6] |= 1 << (b1 & 63)
	b[b2>>6] |= 1 << (b2 & 63)
	b[b3>>6] |= 1 << (b3 & 63)
}

func bloomHas(b *[16]uint64, h uint64) bool {
	b1 := h & 1023
	if b[b1>>6]&(1<<(b1&63)) == 0 {
		return false
	}
	b2 := (h >> 10) & 1023
	if b[b2>>6]&(1<<(b2&63)) == 0 {
		return false
	}
	b3 := (h >> 20) & 1023
	return b[b3>>6]&(1<<(b3&63)) != 0
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
