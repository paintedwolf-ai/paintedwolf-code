package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
)

// MaxMergeBytes bounds each version that is held in memory to join edits. A larger file lands as a
// whole.
const MaxMergeBytes = 16 << 20

// ContentSource writes out the whole content from where it is kept.
type ContentSource func(to io.Writer) error

// FileContent reads a file below a folder that no link may lead out of.
func FileContent(folder, rel string) ContentSource {
	return func(to io.Writer) error {
		root, err := fseffect.OpenReadRoot(folder)
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		file, _, err := root.OpenCanonicalFile(rel)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		_, err = io.Copy(to, file)
		return err
	}
}

// Content is what a file holds. The body of a large file stays at its source.
type Content struct {
	Body   []byte
	SHA256 string
	Large  bool
	Source ContentSource
}

// HeldContent is content that is in memory.
func HeldContent(body []byte) Content {
	return Content{Body: body, SHA256: sha256Hex(body)}
}

// ReadContent reads an open file of the given size, and holds its body only within MaxMergeBytes.
func ReadContent(from io.Reader, size int64, source ContentSource) (Content, int64, error) {
	if size <= MaxMergeBytes {
		body, err := io.ReadAll(io.LimitReader(from, size+1))
		return HeldContent(body), int64(len(body)), err
	}
	sha, read, err := hashCopy(io.Discard, from)
	return Content{SHA256: sha, Large: true, Source: source}, read, err
}

// Empty reports that the file has no bytes.
func (c Content) Empty() bool { return !c.Large && len(c.Body) == 0 }

// SetContent makes the change write this content.
func (ch *PlannedChange) SetContent(content Content) {
	ch.MergedBytes, ch.MergedSHA256, ch.Source = content.Body, content.SHA256, content.Source
	if ch.MergedBytes == nil && !content.Large {
		ch.MergedBytes = []byte{}
	}
}

// Content describes a stored blob and holds its body only within limit.
func (s *Store) Content(sha string, limit int64) (Content, error) {
	body, err := s.ReadBlobLimited(sha, limit)
	if errors.Is(err, textfile.ErrRawTooLarge) {
		return Content{SHA256: sha, Large: true, Source: s.blobContent(sha)}, nil
	}
	return Content{Body: body, SHA256: sha}, err
}

func (s *Store) blobContent(sha string) ContentSource {
	return func(to io.Writer) error {
		blob, err := s.openBlob(sha)
		if err != nil {
			return err
		}
		defer func() { _ = blob.Close() }()
		_, err = io.Copy(to, blob)
		return err
	}
}

// copyContent writes a change's content and refuses bytes that are not the planned ones.
func (tree *promotionTargets) copyContent(to io.Writer, ch PlannedChange) (string, int64, error) {
	source := ch.Source
	switch {
	case ch.MergedBytes != nil || ch.MergedSHA256 == "":
		source = func(to io.Writer) error { _, err := to.Write(ch.MergedBytes); return err }
	case source == nil:
		source = tree.store.blobContent(ch.MergedSHA256)
	}
	copied := digestWriter{to: to, hash: sha256.New()}
	if err := source(&copied); err != nil {
		return "", 0, err
	}
	sha := hex.EncodeToString(copied.hash.Sum(nil))
	if ch.MergedSHA256 != "" && sha != ch.MergedSHA256 {
		return sha, copied.size, fmt.Errorf("%w: planned content of %s changed", ErrCorruptBlob, pathKey(ch.Path))
	}
	return sha, copied.size, nil
}

type digestWriter struct {
	to   io.Writer
	hash hash.Hash
	size int64
}

func (w *digestWriter) Write(raw []byte) (int, error) {
	n, err := w.to.Write(raw)
	_, _ = w.hash.Write(raw[:n])
	w.size += int64(n)
	return n, err
}

func hashCopy(to io.Writer, from io.Reader) (string, int64, error) {
	copied := digestWriter{to: to, hash: sha256.New()}
	_, err := io.Copy(&copied, from)
	return hex.EncodeToString(copied.hash.Sum(nil)), copied.size, err
}

// keptBody keeps what the source history keeps of a file, which is nothing of a larger one.
type keptBody struct {
	body []byte
	over bool
}

func (k *keptBody) Write(raw []byte) (int, error) {
	if k.over || len(k.body)+len(raw) > sourceblob.MaxRevisionContentBytes {
		k.body, k.over = nil, true
	} else {
		k.body = append(k.body, raw...)
	}
	return len(raw), nil
}

func (k *keptBody) bytes() []byte {
	if k.body == nil && !k.over {
		return []byte{}
	}
	return k.body
}
