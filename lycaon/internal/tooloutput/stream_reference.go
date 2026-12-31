package tooloutput

import (
	"context"
	"fmt"
	"io"
)

func (s *StreamSpill) RetentionClaimID() string  { return s.reference.RetentionClaimID }
func (s *StreamSpill) InitiatingClaimID() string { return s.reference.InitiatingClaimID }

func (s *StreamSpill) Open(ctx context.Context) (io.ReadCloser, error) {
	s.mu.Lock()
	if s.closed || s.body == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("stream wrapper no longer owns its body")
	}
	body := s.body
	s.opening++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.opening--; s.mu.Unlock() }()
	reader, err := body.Open(ctx)
	if err != nil {
		return nil, err
	}
	return verifyStreamReadback(reader, s.reference.Blob.Size, s.EmittedSHA256), nil
}

func (s *StreamSpill) releaseDisplay() {
	s.Display = StreamDisplay{}
	if s.releasePreview != nil {
		s.releasePreview()
		s.releasePreview = nil
	}
}

// Close closes this display and discards a text that was not attached.
func (s *StreamSpill) Close() error {
	s.mu.Lock()
	s.closed = true
	s.releaseDisplay()
	body := s.body
	s.mu.Unlock()
	if body == nil {
		return nil
	}
	return body.Close()
}

// Attach stores the exact reference in a durable record, which counts the text
// from then on. persist must not reenter this wrapper. On failure the text stays
// here; once persist succeeds, a cancellation cannot undo the attachment.
func (s *StreamSpill) Attach(ctx context.Context, persist func(context.Context, RetainedStreamReference) error) error {
	if ctx == nil || persist == nil {
		return fmt.Errorf("attachment requires context and a durable record")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed || s.body == nil || s.opening != 0 {
		return fmt.Errorf("stream wrapper has no text to attach")
	}
	body := s.body
	body.mu.Lock()
	busy := body.active != 0 || body.closed || body.closing
	body.mu.Unlock()
	if busy {
		return fmt.Errorf("stream body still has active readers or is closing")
	}
	if err := body.settle(func() error { return persist(ctx, s.reference) }); err != nil {
		return err
	}
	s.body = nil
	s.closed = true
	s.releaseDisplay()
	return nil
}
