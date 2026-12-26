package pythondocuments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sync"
)

// textBlockBytes is how much of a file is in memory at a time.
const textBlockBytes = 1 << 20

// ErrTextChanged reports that the file no longer holds the text that was read.
var ErrTextChanged = errors.New("file changed while it was read")

// Text is the content of a document as it was when it was read. A file longer
// than one block stays on disk, and each block is compared with what was read
// before it is given out. When no handle is open on it, it holds neither a file
// descriptor nor a cached block, and reopens on disk on demand.
type Text struct {
	size   int64
	path   string
	blocks [][sha256.Size]byte // nil when block is the whole text

	mu    sync.Mutex
	refs  int
	file  *os.File
	at    int64 // which block is loaded (-1 when none)
	block []byte
}

// memoryText returns a text that is not in a file. It keeps data.
func memoryText(data []byte) *Text { return &Text{size: int64(len(data)), refs: 1, block: data} }

// readFileText reads f once and returns its text and SHA-256. It takes f over.
// It checks ctx before each block and bounds regular files to their initial size,
// returning ErrTextChanged if the file grew while being read.
func readFileText(ctx context.Context, f *os.File) (*Text, string, error) {
	var (
		limit   int64
		bounded bool
	)
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		limit = info.Size()
		bounded = true
	}
	return readFileTextBounded(ctx, f, f, limit, bounded)
}

func readFileTextBounded(ctx context.Context, r io.Reader, f *os.File, limit int64, bounded bool) (*Text, string, error) {
	closeFile := func() error {
		if f == nil {
			return nil
		}
		return f.Close()
	}
	t := &Text{refs: 1, file: f, at: -1}
	if f != nil {
		t.path = f.Name()
	}
	whole, block := sha256.New(), make([]byte, 0, textBlockBytes)
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", errors.Join(err, closeFile())
		}
		want := textBlockBytes
		if bounded {
			rem := limit - t.size
			if rem <= 0 {
				var extra [1]byte
				n, err := r.Read(extra[:])
				if n > 0 {
					return nil, "", errors.Join(ErrTextChanged, closeFile())
				}
				if err != nil && !errors.Is(err, io.EOF) {
					return nil, "", errors.Join(err, closeFile())
				}
				break
			}
			if rem < int64(want) {
				want = int(rem)
			}
		}
		n, err := io.ReadFull(r, block[:want])
		if n > 0 {
			t.block, t.at = block[:n], int64(len(t.blocks))
			t.blocks = append(t.blocks, sha256.Sum256(t.block))
			_, _ = whole.Write(t.block)
			t.size += int64(n)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if bounded && t.size < limit {
				return nil, "", errors.Join(ErrTextChanged, closeFile())
			}
			break
		}
		if err != nil {
			return nil, "", errors.Join(err, closeFile())
		}
	}
	if len(t.blocks) <= 1 {
		t.block, t.blocks, t.file, t.path, t.at = bytes.Clone(t.block), nil, nil, "", 0
		if err := closeFile(); err != nil {
			return nil, "", err
		}
	}
	return t, hex.EncodeToString(whole.Sum(nil)), nil
}

// Size is the length of the text.
func (t *Text) Size() int64 { return t.size }

// ReadAt reads the text, not what the file holds by now.
func (t *Text) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, os.ErrInvalid
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	read := 0
	for read < len(p) && off < t.size {
		if t.blocks != nil {
			if err := t.load(off / textBlockBytes); err != nil {
				return read, err
			}
		}
		n := copy(p[read:], t.block[off-t.at*textBlockBytes:])
		read, off = read+n, off+int64(n)
	}
	if read < len(p) {
		return read, io.EOF
	}
	return read, nil
}

func (t *Text) load(at int64) error {
	if at == t.at && t.block != nil {
		return nil
	}
	if t.file == nil {
		if t.path == "" {
			return os.ErrClosed
		}
		f, err := os.Open(t.path)
		if errors.Is(err, os.ErrNotExist) {
			return ErrTextChanged
		}
		if err != nil {
			return err
		}
		t.file = f
	}
	start := at * textBlockBytes
	block := make([]byte, min(textBlockBytes, t.size-start))
	if _, err := t.file.ReadAt(block, start); errors.Is(err, io.EOF) || err == nil && sha256.Sum256(block) != t.blocks[at] {
		return ErrTextChanged
	} else if err != nil {
		return err
	}
	t.block, t.at = block, at
	return nil
}

// Bytes returns a copy of the whole text.
func (t *Text) Bytes() ([]byte, error) {
	if t == nil {
		return nil, nil
	}
	t.Retain()
	defer func() { _ = t.Release() }()
	data := make([]byte, t.size)
	if _, err := t.ReadAt(data, 0); err != nil {
		return nil, err
	}
	return data, nil
}

// Retain records another active user of the text.
func (t *Text) Retain() *Text {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refs++
	return t
}

// Release drops one active user and closes the file and drops any cached block
// when the last user leaves.
func (t *Text) Release() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refs > 0 {
		t.refs--
	}
	if t.refs > 0 || t.blocks == nil {
		return nil
	}
	t.block = nil
	t.at = -1
	if t.file == nil {
		return nil
	}
	err := t.file.Close()
	t.file = nil
	return err
}

// Released reports whether all users of the text have released it.
func (t *Text) Released() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refs <= 0
}

func (t *Text) hasFile() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.file != nil
}

func (t *Text) isFileBacked() bool {
	if t == nil {
		return false
	}
	return t.blocks != nil
}

func (t *Text) hasCachedBlock() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.blocks != nil && t.block != nil
}

// Close gives up the file and cached block unconditionally.
func (t *Text) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refs = 0
	if t.blocks != nil {
		t.block = nil
		t.at = -1
	}
	if t.file == nil {
		return nil
	}
	err := t.file.Close()
	t.file = nil
	return err
}
