package workerrecords

import (
	"context"
	"errors"
)

// ErrNoMessageFraming reports a store that was never told how the pack in
// force frames messages, so it cannot size a page.
var ErrNoMessageFraming = errors.New("message framing is not known")

// PageFraming is what the pack writes around messages, in bytes: once for a
// page, and at most for each message on it.
type PageFraming struct {
	Page    int
	Message int
}

// Bytes is the most a page takes whose messages hold these many bytes each.
func (f PageFraming) Bytes(messages ...int) int {
	n := f.Page
	for _, size := range messages {
		n += f.Message + size
	}
	return n
}

// MessageFraming is the framing of each page messages are shown on.
type MessageFraming struct {
	Coordinator PageFraming
	Worker      PageFraming
	// Round frames the instructions a round opens with.
	Round PageFraming
}

// MessageFramingSource returns the framing of the pack in force.
type MessageFramingSource func(ctx context.Context) (MessageFraming, error)

// SetFraming tells messages how the pack in force frames them. Call it before
// the store is shared.
func (m *Messages) SetFraming(source MessageFramingSource) { m.framing = source }

func (source MessageFramingSource) inForce(ctx context.Context) (MessageFraming, error) {
	if source == nil {
		return MessageFraming{}, ErrNoMessageFraming
	}
	return source(ctx)
}

// textBytes is the size of what the sender wrote.
func (m Message) textBytes() int { return len(m.Body) + len(m.ArtifactRef) }
