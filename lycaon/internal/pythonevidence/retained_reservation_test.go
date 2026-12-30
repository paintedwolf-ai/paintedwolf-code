package pythonevidence

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/tooloutput"
)

type blockingStreamPort struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
	failIdx int32
}

func (p *blockingStreamPort) StoreScreened(_ context.Context, artifactID string, content tooloutput.ScreenedOutput) (tooloutput.RetainedStreamReference, error) {
	n := p.calls.Add(1)
	if n == 1 {
		close(p.started)
		<-p.release
	}
	if p.failIdx == n {
		return tooloutput.RetainedStreamReference{}, errors.New("stream write failed")
	}
	return tooloutput.RetainedStreamReference{
		RetentionClaimID: artifactID,
	}, nil
}

func (p *blockingStreamPort) LoadScreened(_ context.Context, _ tooloutput.RetainedStreamReference) ([]byte, error) {
	return nil, nil
}

func (p *blockingStreamPort) ReleaseStream(_ context.Context, _ tooloutput.RetainedStreamReference) error {
	return nil
}

func testPutReq(execID, data string) PutRequest {
	return PutRequest{
		SessionID:   "sess-1",
		Actor:       "agent",
		View:        "workspace",
		ExecutionID: execID,
		Producer:    ProducerPython,
		Data:        []byte(data),
	}
}

func TestRetainedArtifactStoreReservesCountDuringWaitingWriteAndReleasesOnFailure(t *testing.T) {
	t.Parallel()

	t.Run("releases reservation on write failure", func(t *testing.T) {
		port := &blockingStreamPort{
			started: make(chan struct{}),
			release: make(chan struct{}),
			failIdx: 1,
		}
		store, err := NewProductionRetainedArtifactStore(RetainedArtifactConfig{
			MaxArtifacts:     1,
			MaxTotalBytes:    1024,
			MaxArtifactBytes: 1024,
			Screener:         TestSecretScreener{},
			StreamPort:       port,
		})
		if err != nil {
			t.Fatalf("NewProductionRetainedArtifactStore: %v", err)
		}

		var wg sync.WaitGroup
		var firstErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, firstErr = store.Put(t.Context(), testPutReq("exec-1", "abc"))
		}()

		<-port.started
		// Second Put must be rejected while first Put holds the count reservation.
		if _, err := store.Put(t.Context(), testPutReq("exec-2", "def")); !errors.Is(err, ErrArtifactStoreFull) {
			t.Fatalf("concurrent Put err = %v, want ErrArtifactStoreFull", err)
		}

		close(port.release)
		wg.Wait()
		if firstErr == nil {
			t.Fatal("expected first Put to fail")
		}

		// Failed write must release its reservation so a later Put succeeds.
		if _, err := store.Put(t.Context(), testPutReq("exec-3", "ghi")); err != nil {
			t.Fatalf("Put after failed write = %v, want nil", err)
		}
	})

	t.Run("enforces count limit when waiting write succeeds", func(t *testing.T) {
		port := &blockingStreamPort{
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		store, err := NewProductionRetainedArtifactStore(RetainedArtifactConfig{
			MaxArtifacts:     1,
			MaxTotalBytes:    1024,
			MaxArtifactBytes: 1024,
			Screener:         TestSecretScreener{},
			StreamPort:       port,
		})
		if err != nil {
			t.Fatalf("NewProductionRetainedArtifactStore: %v", err)
		}

		var wg sync.WaitGroup
		var firstErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, firstErr = store.Put(t.Context(), testPutReq("exec-1", "abc"))
		}()

		<-port.started
		if _, err := store.Put(t.Context(), testPutReq("exec-2", "def")); !errors.Is(err, ErrArtifactStoreFull) {
			t.Fatalf("concurrent Put err = %v, want ErrArtifactStoreFull", err)
		}

		close(port.release)
		wg.Wait()
		if firstErr != nil {
			t.Fatalf("first Put err = %v, want nil", firstErr)
		}
		if _, err := store.Put(t.Context(), testPutReq("exec-3", "ghi")); err != nil || store.TotalBytes() != 3 {
			t.Fatalf("replacement: %v, retained %d bytes", err, store.TotalBytes())
		}
	})
}

func TestRetainedArtifactStoreReservesBytesDuringWaitingWriteAndReleasesOnFailure(t *testing.T) {
	t.Parallel()

	port := &blockingStreamPort{
		started: make(chan struct{}),
		release: make(chan struct{}),
		failIdx: 1,
	}
	store, err := NewProductionRetainedArtifactStore(RetainedArtifactConfig{
		MaxArtifacts:     10,
		MaxTotalBytes:    10,
		MaxArtifactBytes: 10,
		Screener:         TestSecretScreener{},
		StreamPort:       port,
	})
	if err != nil {
		t.Fatalf("NewProductionRetainedArtifactStore: %v", err)
	}

	var wg sync.WaitGroup
	var firstErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, firstErr = store.Put(t.Context(), testPutReq("exec-1", "123456"))
	}()

	<-port.started
	// 6 reserved + 6 requested = 12 > 10 must fail even though count limit is 10.
	if _, err := store.Put(t.Context(), testPutReq("exec-2", "abcdef")); !errors.Is(err, ErrArtifactStoreFull) {
		t.Fatalf("concurrent 6-byte Put err = %v, want ErrArtifactStoreFull", err)
	}

	close(port.release)
	wg.Wait()
	if firstErr == nil {
		t.Fatal("expected first Put to fail")
	}

	// Reservation released: a 6-byte Put now succeeds.
	if _, err := store.Put(t.Context(), testPutReq("exec-3", "abcdef")); err != nil {
		t.Fatalf("6-byte Put after failed write = %v, want nil", err)
	}
	if got := store.TotalBytes(); got != 6 {
		t.Fatalf("TotalBytes() = %d, want 6", got)
	}
}

func TestRetainedOutputReleasesOnlySupersededStreams(t *testing.T) {
	port := &stubRetainedStreamPort{}
	store := NewTestRetainedArtifactStore(RetainedArtifactConfig{
		StreamPort:    port,
		MaxTotalBytes: 10,
	})
	put := func(data string) string {
		t.Helper()
		result, err := store.Put(t.Context(), testPutReq("exec", data))
		if err != nil {
			t.Fatalf("put retained stream: %v", err)
		}
		return result.ArtifactID
	}
	first, second := put("1234"), put("5678")
	if _, err := store.Put(t.Context(), testPutReq("exec", "too large to fit")); !errors.Is(err, ErrArtifactStoreFull) || len(port.blobs) != 2 {
		t.Fatalf("impossible replacement: %v, streams=%v", err, port.blobs)
	}
	third := put("abcde")
	if port.blobs[first] != nil || string(port.blobs[second]) != "5678" || string(port.blobs[third]) != "abcde" {
		t.Fatalf("replacement lost the wrong streams: %v", port.blobs)
	}
	last := put("0123456789")
	if len(port.blobs) != 1 || string(port.blobs[last]) != "0123456789" || store.TotalBytes() != 10 {
		t.Fatalf("replacement left streams: %v", port.blobs)
	}
}
