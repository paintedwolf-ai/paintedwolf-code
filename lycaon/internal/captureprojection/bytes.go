package captureprojection

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Bytes is a byte-exact screened projection, with the usual capture provenance.
type Bytes struct {
	Value    []byte
	Metadata Metadata
}

// LimitError refuses work before a projection's declared resource envelope.
type LimitError struct {
	Resource          string
	Maximum, Observed int64
	// StreamVolume marks a limit on the screened stream's own bytes.
	StreamVolume bool
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("%s: requested %d, maximum %d", e.Resource, e.Observed, e.Maximum)
}

// ScreeningLimit preserves the resource accounting of a projection refusal.
func ScreeningLimit(err error) *LimitError {
	var limit *LimitError
	if errors.As(err, &limit) {
		return limit
	}
	var stream *secretmatch.StreamLimitError
	if errors.As(err, &stream) {
		return &LimitError{Resource: stream.Resource, Maximum: stream.Maximum, Observed: stream.Observed, StreamVolume: stream.BoundsStreamVolume()}
	}
	return nil
}

// BytesSpans projects one bounded detector unit. Larger streams use ScreenStream;
// slicing independent units at a caller's chunk boundaries is not screening.
func (p *Projector) BytesSpans(ctx context.Context, scope Scope, label string, value []byte) (Bytes, []Span, error) {
	if len(value) > secretmatch.MaxScreenWindowBytes {
		return Bytes{}, nil, &LimitError{Resource: secretmatch.ScreenInputBytes, Maximum: secretmatch.MaxScreenWindowBytes, Observed: int64(len(value)), StreamVolume: true}
	}
	if ctx != nil && ctx.Err() != nil {
		return Bytes{}, nil, ctx.Err()
	}
	safe, spans, err := p.TextSpans(ctx, scope, label, string(value))
	if err != nil {
		return Bytes{}, nil, err
	}
	return Bytes{Value: []byte(safe.Value), Metadata: safe.Metadata}, spans, nil
}
