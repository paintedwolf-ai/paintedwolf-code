package blobstore

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// OpenStream uses the selected bounded single-worker decoder profile. The
// caller reserves StreamReaderMemoryReservation before opening and keeps that
// lease until Close. Generic Open consumers retain their existing profile.
func (s Store) OpenStream(b Blob) (io.ReadCloser, error) { return s.openReader(b, true) }

type ioErrReader struct {
	r       io.Reader
	readAny bool
	err     error
}

func (r *ioErrReader) Read(p []byte) (int, error) {
	r.readAny = true
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

func (s Store) openReader(b Blob, bounded bool) (io.ReadCloser, error) {
	if !s.Available() {
		return nil, ErrNoStore
	}
	rel, err := s.findEntry(b.ID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(s.Root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	src := &ioErrReader{r: f}
	var dec *zstd.Decoder
	if bounded {
		dec, err = zstdcodec.NewStreamDecoder(src)
	} else {
		dec, err = zstd.NewReader(src)
	}
	if err != nil {
		_ = f.Close()
		if src.err != nil {
			return nil, src.err
		}
		return nil, fmt.Errorf("blobstore: open blob decoder: %w", err)
	}
	return &decompressingBlob{file: f, src: src, dec: dec}, nil
}
