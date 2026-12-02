package secretcap

// bits and masks describe the sextets of the base64 quanta enclosing a
// value. Bits belonging to adjacent bytes are unconstrained.
type embeddedEcho struct {
	bits, masks     []byte
	first, required int
}

func newEmbeddedEcho(value string, offset int) embeddedEcho {
	firstBit, lastBit := offset*8, (offset+len(value))*8
	size := 4 * ((offset + len(value) + 2) / 3)
	p := embeddedEcho{bits: make([]byte, size), masks: make([]byte, size), first: firstBit / 6, required: (lastBit + 5) / 6}
	for bit := firstBit; bit < lastBit; bit++ {
		place := byte(1 << (5 - bit%6))
		p.masks[bit/6] |= place
		i := bit - firstBit
		if value[i/8]&(1<<(7-i%8)) != 0 {
			p.bits[bit/6] |= place
		}
	}
	return p
}

func sextet(c byte) (value, alphabet byte) {
	switch {
	case c >= 'A' && c <= 'Z':
		return c - 'A', 0
	case c >= 'a' && c <= 'z':
		return c - 'a' + 26, 0
	case c >= '0' && c <= '9':
		return c - '0' + 52, 0
	case c == '+':
		return 62, 1
	case c == '/':
		return 63, 1
	case c == '-':
		return 62, 2
	case c == '_':
		return 63, 2
	default:
		return 0, 4
	}
}

// match returns -1 for a mismatch, 0 for an incomplete candidate, or
// the number of bytes occupied by the matched groups including their padding.
func (p embeddedEcho) match(src []byte, final bool) int {
	var alphabet byte
	run := 0
	for ; run < len(p.bits) && run < len(src); run++ {
		value, kind := sextet(src[run])
		if kind == 4 {
			break
		}
		if alphabet|kind == 3 {
			// A following character can start a different encoding. It
			// cannot invalidate value bits that are already complete.
			if run >= p.required {
				break
			}
			return -1
		}
		alphabet |= kind
		// The leading mixed sextet is validated when its following exact
		// sextets arrive; until then those leading characters are held.
		if run > p.first && value&p.masks[run] != p.bits[run] {
			return -1
		}
	}
	if run == len(src) && run < len(p.bits) && !final {
		return 0
	}
	if run < p.required {
		return -1
	}
	first, _ := sextet(src[p.first])
	if first&p.masks[p.first] != p.bits[p.first] {
		return -1
	}
	stop := run
	for stop < len(p.bits) && stop < len(src) && src[stop] == '=' {
		stop++
	}
	if stop == len(src) && stop < len(p.bits) && !final {
		return 0
	}
	return stop
}
