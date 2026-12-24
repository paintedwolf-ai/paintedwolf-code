package tooloutput

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

const retainedStreamName = "command-stream.bin"

// RetainedStreamReference is the exact identity a durable record of a stored
// text persists. Initiating provenance never substitutes for the actual claim.
type RetainedStreamReference struct {
	Blob              blobstore.Blob
	RetentionClaimID  string
	InitiatingClaimID string
	// DiskBytes is what the text and its published copy take on disk.
	DiskBytes int64
}

// OpenRetainedStream reads a text that a durable record names. Reading fails at
// the end unless the bytes are the recorded ones.
func OpenRetainedStream(ctx context.Context, store blobstore.Store, reference RetainedStreamReference, memory StreamMemoryAdmission) (io.ReadCloser, error) {
	blob := reference.Blob
	if blob.ID == "" || blob.Name != retainedStreamName || blob.Size < 0 || blob.Size > 256<<20 || reference.InitiatingClaimID == "" || !strings.HasPrefix(reference.RetentionClaimID, reference.InitiatingClaimID+":stream-reference:") {
		return nil, fmt.Errorf("invalid retained command stream identity")
	}
	// The store finds the text by its content identity; a recorded path that
	// disagrees belongs to something else.
	if blob.Rel != ToolOutputSpillDir+"/"+blob.ID+"/"+blob.Name {
		return nil, fmt.Errorf("retained stream path disagrees with content identity")
	}
	release, err := memory.Reserve(ctx, zstdcodec.StreamReaderMemoryReservation)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("stream reader memory admission returned no release")
	}
	store.Dir = ToolOutputSpillDir
	reader, err := store.OpenVerifiedStream(blob)
	if err != nil {
		release()
		return nil, err
	}
	return &leasedReader{ReadCloser: reader, release: release}, nil
}

// RemoveRetainedStream gives up one claim on a stored text and deletes the text
// once no record and no other claim needs it. It may be repeated.
func RemoveRetainedStream(store blobstore.Store, claim, blobID string) error {
	store.Dir = ToolOutputSpillDir
	if err := store.Release(claim, []string{blobID}); err != nil {
		return err
	}
	removed, err := store.DiscardStagedBefore(blobID, time.Now().Add(time.Second))
	if err != nil || removed || store.Retained == nil {
		return err
	}
	recorded, err := store.Retained(blobID)
	if err == nil && !recorded {
		err = errStillClaimed
	}
	return err
}

var errStillClaimed = errors.New("stored text is still claimed")

// leasedReader returns what its reading held when it is closed.
type leasedReader struct {
	io.ReadCloser
	once    sync.Once
	err     error
	release func()
}

func (r *leasedReader) Close() error {
	r.once.Do(func() {
		r.err = r.ReadCloser.Close()
		r.release()
	})
	return r.err
}
