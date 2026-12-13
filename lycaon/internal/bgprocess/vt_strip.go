package bgprocess

import (
	"strings"
	"unicode/utf8"
)

type vtState uint8

const (
	vtGround vtState = iota
	vtEscape
	vtEscapeIntermediate
	vtCSI
	vtOSC
	vtOSCEsc
	vtString    // DCS, SOS, PM, APC terminated by ST (ESC \)
	vtStringEsc // saw ESC inside DCS/SOS/PM/APC
)

// VTSnapshot captures the parser state at a stream offset so VT stripping
// stays accurate even after earlier bytes are evicted from the ring buffer.
type VTSnapshot struct {
	state     vtState
	pendingCR bool
}

// VTStripper strips ANSI/VT control sequences statefully across arbitrary chunk
// boundaries while preserving split multibyte UTF-8 sequences.
type VTStripper struct {
	state       vtState
	pendingCR   bool
	utf8Buf     [utf8.UTFMax]byte
	utf8Len     int
	strippedAny bool
}

// NewVTStripperFrom creates a VTStripper initialized at a previously captured
// stream-boundary state (for example, at the head of an evicted ring buffer).
func NewVTStripperFrom(snap VTSnapshot) *VTStripper {
	return &VTStripper{
		state:     snap.state,
		pendingCR: snap.pendingCR,
	}
}

// Snapshot returns the current parser state for recording at chunk boundaries.
func (s *VTStripper) Snapshot() VTSnapshot {
	return VTSnapshot{state: s.state, pendingCR: s.pendingCR}
}

// Write feeds a chunk of PTY bytes and returns the stripped UTF-8 text emitted
// so far. Incomplete escape sequences or trailing partial UTF-8 bytes are held
// until the next Write or Flush.
func (s *VTStripper) Write(p []byte) string {
	if len(p) == 0 {
		return ""
	}
	var out strings.Builder
	out.Grow(len(p))
	for _, b := range p {
		s.step(b, &out)
	}
	return out.String()
}

// Flush finishes any buffered trailing bytes at end-of-stream. Incomplete VT
// escape sequences at EOF are discarded.
func (s *VTStripper) Flush() string {
	var out strings.Builder
	if s.utf8Len > 0 {
		out.Write(s.utf8Buf[:s.utf8Len])
		s.utf8Len = 0
	}
	s.pendingCR = false
	s.state = vtGround
	return out.String()
}

// StrippedAny reports whether any VT escape or control byte was stripped.
func (s *VTStripper) StrippedAny() bool {
	return s.strippedAny
}

// StripVT strips VT control sequences from text starting in ground state.
func StripVT(text string, eof bool) (string, bool) {
	return StripVTFrom(VTSnapshot{}, text, eof)
}

// StripVTFrom strips VT control sequences from text starting from snap. When
// eof is false, an incomplete trailing escape sequence or partial UTF-8 rune
// is held back rather than emitted partially.
func StripVTFrom(snap VTSnapshot, text string, eof bool) (string, bool) {
	st := NewVTStripperFrom(snap)
	if snap.state != vtGround || snap.pendingCR {
		st.strippedAny = true
	}
	out := st.Write([]byte(text))
	if eof {
		out += st.Flush()
	}
	return out, st.StrippedAny()
}

func (s *VTStripper) step(b byte, out *strings.Builder) {
	switch s.state {
	case vtGround:
		s.stepGround(b, out)
	case vtEscape:
		s.stepEscape(b)
	case vtEscapeIntermediate:
		if b >= 0x20 && b <= 0x2f {
			return
		}
		if b >= 0x30 && b <= 0x7e {
			s.state = vtGround
			return
		}
		if b == 0x1b {
			s.state = vtEscape
			return
		}
		s.state = vtGround
	case vtCSI:
		if b >= 0x40 && b <= 0x7e {
			s.state = vtGround
			return
		}
		if b == 0x1b {
			s.state = vtEscape
			return
		}
		if b == 0x18 || b == 0x1a { // CAN / SUB cancel sequence
			s.state = vtGround
		}
	case vtOSC:
		switch b {
		case 0x07: // BEL terminates OSC
			s.state = vtGround
		case 0x1b:
			s.state = vtOSCEsc
		case 0x18, 0x1a:
			s.state = vtGround
		}
	case vtOSCEsc:
		if b == '\\' {
			s.state = vtGround
			return
		}
		if b == 0x1b {
			return
		}
		s.state = vtOSC
	case vtString:
		switch b {
		case 0x1b:
			s.state = vtStringEsc
		case 0x18, 0x1a:
			s.state = vtGround
		}
	case vtStringEsc:
		if b == '\\' {
			s.state = vtGround
			return
		}
		if b == 0x1b {
			return
		}
		s.state = vtString
	}
}

func (s *VTStripper) stepGround(b byte, out *strings.Builder) {
	// If we are accumulating a multibyte UTF-8 rune, continue or flush on invalid byte.
	if s.utf8Len > 0 {
		if (b & 0xc0) == 0x80 {
			s.utf8Buf[s.utf8Len] = b
			s.utf8Len++
			if utf8.FullRune(s.utf8Buf[:s.utf8Len]) {
				out.Write(s.utf8Buf[:s.utf8Len])
				s.utf8Len = 0
			}
			return
		}
		// Non-continuation byte interrupts incomplete UTF-8; emit buffered bytes first.
		out.Write(s.utf8Buf[:s.utf8Len])
		s.utf8Len = 0
	}

	if s.pendingCR {
		s.pendingCR = false
		if b == '\n' {
			out.WriteByte('\n')
			return
		}
		// Standalone CR stripped (progress bar / overwrite).
		s.strippedAny = true
	}

	if b == 0x1b {
		s.state = vtEscape
		s.strippedAny = true
		return
	}
	if b == '\r' {
		s.pendingCR = true
		return
	}
	if b == '\n' || b == '\t' {
		out.WriteByte(b)
		return
	}
	if b < 0x20 || b == 0x7f {
		s.strippedAny = true
		return
	}
	if b < 0x80 {
		out.WriteByte(b)
		return
	}
	// Multibyte UTF-8 lead byte (or stray continuation byte).
	if (b & 0xc0) == 0x80 {
		// Stray continuation byte (e.g. after ring-buffer eviction split a rune); drop cleanly.
		s.strippedAny = true
		return
	}
	s.utf8Buf[0] = b
	s.utf8Len = 1
}

func (s *VTStripper) stepEscape(b byte) {
	switch {
	case b == '[':
		s.state = vtCSI
	case b == ']':
		s.state = vtOSC
	case b == 'P' || b == 'X' || b == '^' || b == '_':
		s.state = vtString
	case b >= 0x20 && b <= 0x2f:
		s.state = vtEscapeIntermediate
	case b >= 0x30 && b <= 0x7e:
		s.state = vtGround
	case b == 0x1b:
		s.state = vtEscape
	default:
		s.state = vtGround
	}
}
