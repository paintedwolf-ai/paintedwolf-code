package secretmatch

import (
	"context"
	"encoding/base64"
	"strings"
)

// begunValueBytes is the shortest start that tells a protected value from
// ordinary text. Shorter values count from half their length.
const begunValueBytes = 8

// BegunValue returns how many bytes at the end of text follow from the first
// byte that makes an unfinished protected value recognizable. Text before that
// byte never becomes part of a later answer.
func (m *Matcher) BegunValue(ctx context.Context, text string, admission StreamMemoryAdmission) (int, error) {
	memory := &streamMemory{maximum: StreamMemoryBytes, ctx: ctx, admission: admission}
	defer func() { memory.release(memory.used) }()
	needles, err := m.streamEvidence(ctx, memory)
	if err != nil {
		return 0, err
	}
	begun := 0
	for _, n := range needles {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		spelling := n.needle.text
		floor := max(1, min(begunValueBytes, (len(spelling)+1)/2))
		if size := begunSpelling(text, spelling, begun+floor-1); size > 0 {
			begun = size - floor + 1
		}
	}
	return begun, nil
}

// begunSpelling returns the length of the longest unfinished start of spelling
// at the end of text, if it is longer than over, and zero otherwise.
func begunSpelling(text, spelling string, over int) int {
	for size := min(len(spelling)-1, len(text)); size > over; size-- {
		if strings.HasSuffix(text, spelling[:size]) {
			return size
		}
	}
	return 0
}

// begunNeedle returns how many bytes at the end of text may begin a value.
func begunNeedle(text string, needles []streamNeedle) int {
	begun := 0
	for _, n := range needles {
		begun = max(begun, begunSpelling(text, n.needle.text, begun))
	}
	return begun
}

// begunEcho returns the start of the base64 text that ends text when what it
// encodes so far ends in the start of a managed value, and len(text) otherwise.
func begunEcho(text string, needles []streamNeedle) int {
	start := len(text)
	for start > 0 && base64Byte(text[start-1]) {
		start--
	}
	run := text[start:]
	encoding := base64.RawStdEncoding
	if strings.ContainsAny(run, "-_") {
		encoding = base64.RawURLEncoding
	}
	for offset := 0; offset < 4 && len(run)-offset >= 2; offset++ {
		encoded := run[offset:]
		if len(encoded)%4 == 1 {
			encoded = encoded[:len(encoded)-1]
		}
		decoded, err := encoding.DecodeString(encoded)
		if err != nil {
			continue
		}
		for _, n := range needles {
			if n.managedWhole() && begunSpelling(string(decoded), n.value.Secret, 0) > 0 {
				return start
			}
		}
	}
	return len(text)
}

// managedWhole reports the plain spelling of a whole managed value.
func (n streamNeedle) managedWhole() bool {
	return IsManagedRule(n.value.RuleID) && n.needle.whole && n.needle.text == n.value.Secret && n.value.Secret != ""
}
