package blobstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
)

// ErrCorruptStream reports a stored stream whose content or metadata is proven
// damaged rather than transiently unreadable.
var ErrCorruptStream = errors.New("blobstore: stored stream is damaged")

// OpenVerifiedStream opens a stored stream whose last read fails unless the
// bytes were the ones blob names. The caller reserves the decoder, as for OpenStream.
func (s Store) OpenVerifiedStream(blob Blob) (io.ReadCloser, error) {
	if blob.Size < 0 {
		return nil, fmt.Errorf("%w: stored stream has a negative size", ErrCorruptStream)
	}
	reader, err := s.OpenStream(blob)
	if err != nil {
		return nil, err
	}
	return &verifiedStream{ReadCloser: reader, blob: blob, digest: sha256.New()}, nil
}

type verifiedStream struct {
	io.ReadCloser
	blob   Blob
	digest hash.Hash
	size   int64
}

func (v *verifiedStream) Read(p []byte) (int, error) {
	n, err := v.ReadCloser.Read(p)
	v.size += int64(n)
	if v.size > v.blob.Size {
		return 0, fmt.Errorf("%w: stored stream is longer than the %d bytes recorded", ErrCorruptStream, v.blob.Size)
	}
	_, _ = v.digest.Write(p[:n])
	if err == io.EOF && (v.size != v.blob.Size || !v.blob.MatchesContentDigest(hex.EncodeToString(v.digest.Sum(nil)))) {
		return n, fmt.Errorf("%w: stored stream differs from the bytes recorded", ErrCorruptStream)
	}
	return n, err
}

// MatchesContentDigest checks plaintext identity using the store's filename-bound
// addressing rule. A blob ID is not itself the plaintext SHA-256.
func (b Blob) MatchesContentDigest(digest string) bool {
	return isHexDigest(digest) && attachmentID(digest, b.Name) == b.ID
}
