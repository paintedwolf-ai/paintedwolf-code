package secretmatch

import (
	"context"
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
		for size := min(len(spelling)-1, len(text)); size-floor+1 > begun; size-- {
			if strings.HasSuffix(text, spelling[:size]) {
				begun = size - floor + 1
				break
			}
		}
	}
	return begun, nil
}
