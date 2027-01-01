package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
)

// MaxMergeBytes bounds each version that is held in memory to join edits. A larger file lands as a
// whole.
const MaxMergeBytes = 16 << 20

// ContentSource is a file below a folder that no link may lead out of.
type ContentSource struct{ Root, Rel string }

func (s ContentSource) open() (io.ReadCloser, error) {
	root, err := fseffect.OpenReadRoot(s.Root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	file, _, err := root.OpenCanonicalFile(s.Rel)
	if err != nil {
		return nil, err
	}
	return file, nil
}

// Content is what a file holds. The body of a large file stays at its source.
type Content struct {
	Body   []byte
	SHA256 string
	Large  bool
	Source *ContentSource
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
	return Content{SHA256: sha, Large: true, Source: &source}, read, err
}

// Empty reports that the file has no bytes.
func (c Content) Empty() bool { return !c.Large && len(c.Body) == 0 }

// Read returns the whole body, whatever its size.
func (c Content) Read() ([]byte, error) {
	if !c.Large {
		return c.Body, nil
	}
	from, err := c.Source.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = from.Close() }()
	body, err := io.ReadAll(from)
	if err == nil && sha256Hex(body) != c.SHA256 {
		err = fmt.Errorf("%w: %s changed", ErrCorruptBlob, c.Source.Rel)
	}
	return body, err
}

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
		dir, name := filepath.Split(s.BlobPath(sha))
		return Content{SHA256: sha, Large: true, Source: &ContentSource{Root: dir, Rel: name}}, nil
	}
	return Content{Body: body, SHA256: sha}, err
}

func (tree *promotionTargets) openContent(ch PlannedChange) (io.ReadCloser, error) {
	switch {
	case ch.MergedBytes != nil || ch.MergedSHA256 == "":
		return io.NopCloser(bytes.NewReader(ch.MergedBytes)), nil
	case ch.Source != nil:
		return ch.Source.open()
	default:
		return tree.store.openBlob(ch.MergedSHA256)
	}
}

// copyContent writes a change's content and refuses bytes that are not the planned ones.
func (tree *promotionTargets) copyContent(to io.Writer, ch PlannedChange) (string, int64, error) {
	from, err := tree.openContent(ch)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = from.Close() }()
	sha, size, err := hashCopy(to, from)
	if err == nil && ch.MergedSHA256 != "" && sha != ch.MergedSHA256 {
		err = fmt.Errorf("%w: planned content of %s changed", ErrCorruptBlob, pathKey(ch.Path))
	}
	return sha, size, err
}

func hashCopy(to io.Writer, from io.Reader) (string, int64, error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(hash, to), from)
	return hex.EncodeToString(hash.Sum(nil)), size, err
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
