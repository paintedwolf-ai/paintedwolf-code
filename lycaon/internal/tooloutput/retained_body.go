package tooloutput

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// retainedBody is a stored text that no durable record names yet. It holds the
// room and the metadata lease of the text until a record takes them over or the
// text is discarded.
type retainedBody struct {
	reference       RetainedStreamReference
	store           blobstore.Store
	room            *Room
	memory          StreamMemoryAdmission
	releaseState    func()
	mu              sync.Mutex
	closed, closing bool
	active          int
}

func (s *retainedBody) Open(ctx context.Context) (io.ReadCloser, error) {
	s.mu.Lock()
	closed := s.closed || s.closing
	s.mu.Unlock()
	if closed {
		return nil, fmt.Errorf("stream spill has been released")
	}
	// Admission may wait for another reader's lease. Never retain the spill
	// mutex while waiting: that reader needs it to finish closing.
	release, err := s.memory.Reserve(ctx, zstdcodec.StreamReaderMemoryReservation)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("stream reader memory admission returned no release")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	if s.closed || s.closing {
		release()
		return nil, fmt.Errorf("stream spill has been released")
	}
	reader, err := s.store.OpenStream(s.reference.Blob)
	if err != nil {
		release()
		return nil, err
	}
	s.active++
	return &leasedReader{ReadCloser: reader, release: func() {
		release()
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}}, nil
}

// settle commits the durable record and hands the text over in one step so no
// concurrent requester sees both the reservation and the committed row.
func (s *retainedBody) settle(persist func() error) error {
	if err := s.room.Settle(persist); err != nil {
		return err
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.releaseState()
	return nil
}

// Close discards the text unless something else needs it, in which case that
// record or claim counts it. A failed or early Close keeps the room and may be
// repeated.
func (s *retainedBody) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closing = true
	if s.active != 0 {
		return fmt.Errorf("stream spill still has active readers; accounting remains reserved")
	}
	if err := RemoveRetainedStream(s.store, s.reference.RetentionClaimID, s.reference.Blob.ID); err != nil {
		return err
	}
	s.closed = true
	s.room.Close()
	s.releaseState()
	return nil
}
