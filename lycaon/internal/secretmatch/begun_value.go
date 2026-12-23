package secretmatch

import (
	"context"
	"strings"
)

// begunValueBytes is the shortest start that tells a protected value from
// ordinary text. Shorter values count from half their length.
const begunValueBytes = 8

// BegunValue returns the length of the longest end of text that starts, but
// does not complete, a spelling of a protected value.
func (m *Matcher) BegunValue(ctx context.Context, text string, admission StreamMemoryAdmission) (int, error) {
	memory := &streamMemory{maximum: StreamMemoryBytes, ctx: ctx, admission: admission}
	defer func() { memory.release(memory.used) }()
	needles, err := m.streamEvidence(ctx, memory)
	if err != nil {
		return 0, err
	}
	longest := 0
	for _, n := range needles {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		spelling := n.needle.text
		floor := max(longest+1, min(begunValueBytes, (len(spelling)+1)/2))
		for size := min(len(spelling)-1, len(text)); size >= floor; size-- {
			if strings.HasSuffix(text, spelling[:size]) {
				longest = size
				break
			}
		}
	}
	return longest, nil
}
