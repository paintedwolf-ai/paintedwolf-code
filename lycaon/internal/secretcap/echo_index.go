package secretcap

// Every admitted value is at least four bytes. At positions two and three
// its exact spellings and each embedded base64 alignment constrain a pair of
// bytes. Indexing that pair identifies candidates without touching the others.
type echoIndex struct {
	present    [1024]uint64
	candidates map[uint16]*echoPatterns
}

func echoPair(a, b byte) uint16 { return uint16(a)<<8 | uint16(b) }

func (idx *echoIndex) entry(a, b byte) *echoPatterns {
	key := echoPair(a, b)
	if p := idx.candidates[key]; p != nil {
		return p
	}
	p := new(echoPatterns)
	idx.candidates[key] = p
	idx.present[key>>6] |= 1 << (key & 63)
	return p
}

func indexEchoes(patterns echoPatterns) *echoIndex {
	idx := &echoIndex{candidates: make(map[uint16]*echoPatterns)}
	// A reference passes whole, so the walk has to stop at one.
	idx.entry(referenceForm[2], referenceForm[3])
	for _, p := range patterns.exact {
		if len(p.text) < 4 {
			return nil
		}
		group := idx.entry(p.text[2], p.text[3])
		group.exact = append(group.exact, p)
	}
	for _, p := range patterns.embedded {
		for _, a := range p.spellingsAt(2) {
			for _, b := range p.spellingsAt(3) {
				group := idx.entry(a, b)
				group.embedded = append(group.embedded, p)
			}
		}
	}
	return idx
}

// The last three positions may start an unfinished spelling. The ordinary
// matcher handles those bytes, including at the end of a failed transfer.
func (idx *echoIndex) literalPrefix(src []byte, limit int) int {
	end := min(limit, len(src)-3)
	for i := 0; i < end; i++ {
		pair := echoPair(src[i+2], src[i+3])
		if idx.present[pair>>6]&(1<<(pair&63)) != 0 {
			return i
		}
	}
	return end
}

func (p embeddedEcho) spellingsAt(pos int) []byte {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/-_"
	var out []byte
	for i := range len(letters) {
		value, _ := sextet(letters[i])
		if value&p.masks[pos] == p.bits[pos] {
			out = append(out, letters[i])
		}
	}
	return out
}

func (r *Resolution) echoBindings() []echoBinding {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]echoBinding, 0, len(r.values))
	for id, v := range r.values {
		result = append(result, echoBinding{id, v.value})
	}
	return result
}
