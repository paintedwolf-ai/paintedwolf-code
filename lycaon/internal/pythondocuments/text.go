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

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// textBlockBytes is how much of a file is in memory at a time.
const textBlockBytes = 1 << 20

// ErrTextChanged reports that the file no longer holds the text that was read.
var ErrTextChanged = errors.New("file changed while it was read")

type textState uint8

const (
	textInUse textState = iota
	textReleased
	textClosed
)

// Text is the content of a document as it was when it was read.
//
// A Text comes either from memory (reopen == nil) or from a file
// (reopen != nil). A file-backed Text records its size, a SHA-256 hash for
// every block (including single-block files), and a reopen function supplied
// by whoever opened it first using the same fseffect rules.
//
// Lifecycle states:
//   - in use (refs > 0): may hold an open file descriptor and one cached block.
//   - released (refs == 0, not closed): holds neither file nor bytes for any
//     file-backed Text regardless of size; Retain transitions back to in use.
//   - closed (final): ReadAt and Retain return os.ErrClosed.
type Text struct {
	size   int64
	blocks [][sha256.Size]byte
	reopen func() (*os.File, error)

	mu    sync.Mutex
	state textState
	refs  int
	file  *os.File
	at    int64 // which block is loaded (-1 when none)
	block []byte
}

// memoryText returns a text that is not in a file. It keeps data.
func memoryText(data []byte) *Text {
	return &Text{
		size:  int64(len(data)),
		state: textInUse,
		refs:  1,
		block: data,
	}
}

type fileHandleStamp struct {
	obs     fspath.FileObservation
	size    int64
	modTime int64
}

func captureFileHandleStamp(info os.FileInfo) fileHandleStamp {
	return fileHandleStamp{
		obs:     fspath.ObserveFile(info),
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
	}
}

// readFileText reads f once and returns its text and SHA-256. It takes f over
// and uses reopen (with the same fseffect rules) if the text is later reopened
// after being released. It checks ctx before each block, bounds regular files
// to their initial size, and verifies that the handle's identity, size, mtime,
// and ctime did not change between before the first block and after the last.
func readFileText(ctx context.Context, f *os.File, reopen func() (*os.File, error)) (*Text, string, error) {
	t, sha, _, err := readFileTextWithInfo(ctx, f, reopen)
	return t, sha, err
}

func readFileTextWithInfo(ctx context.Context, f *os.File, reopen func() (*os.File, error)) (*Text, string, os.FileInfo, error) {
	beforeInfo, err := f.Stat()
	if err != nil {
		return nil, "", nil, errors.Join(err, f.Close())
	}
	var (
		limit   int64
		bounded bool
	)
	if beforeInfo.Mode().IsRegular() {
		limit = beforeInfo.Size()
		bounded = true
	}
	t, sha, err := readFileTextBoundedWithInfo(ctx, f, f, reopen, limit, bounded, beforeInfo)
	if err != nil {
		return nil, "", nil, err
	}
	return t, sha, beforeInfo, nil
}

func textBlockCap(remaining int64, bounded bool) int {
	if !bounded || remaining >= textBlockBytes {
		return textBlockBytes
	}
	if remaining <= 0 {
		return 0
	}
	return int(remaining)
}

func readFileTextBounded(ctx context.Context, r io.Reader, f *os.File, reopen func() (*os.File, error), limit int64, bounded bool) (*Text, string, error) {
	var beforeInfo os.FileInfo
	if f != nil {
		var err error
		beforeInfo, err = f.Stat()
		if err != nil {
			return nil, "", errors.Join(err, f.Close())
		}
	}
	return readFileTextBoundedWithInfo(ctx, r, f, reopen, limit, bounded, beforeInfo)
}

func readFileTextBoundedWithInfo(ctx context.Context, r io.Reader, f *os.File, reopen func() (*os.File, error), limit int64, bounded bool, beforeInfo os.FileInfo) (*Text, string, error) {
	closeFile := func() error {
		if f == nil {
			return nil
		}
		return f.Close()
	}
	var (
		hasStamp    bool
		beforeStamp fileHandleStamp
	)
	if beforeInfo != nil {
		hasStamp = true
		beforeStamp = captureFileHandleStamp(beforeInfo)
	}
	t := &Text{
		reopen: reopen,
		state:  textInUse,
		refs:   1,
		file:   f,
		at:     -1,
	}
	whole := sha256.New()
	block := make([]byte, textBlockCap(limit, bounded))
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", errors.Join(err, closeFile())
		}
		want := textBlockCap(limit-t.size, bounded)
		if bounded && want == 0 {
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
	if hasStamp && f != nil {
		afterInfo, err := f.Stat()
		if err != nil {
			return nil, "", errors.Join(err, closeFile())
		}
		if captureFileHandleStamp(afterInfo) != beforeStamp {
			return nil, "", errors.Join(ErrTextChanged, closeFile())
		}
	}
	if !bounded && cap(t.block) > len(t.block) {
		t.block = bytes.Clone(t.block)
	}
	return t, hex.EncodeToString(whole.Sum(nil)), nil
}

// Size is the length of the text.
func (t *Text) Size() int64 { return t.size }

// ReadAt reads the text, not what the file holds by now. It requires the text
// to be in use; reading a released or closed text returns os.ErrClosed.
func (t *Text) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, os.ErrInvalid
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != textInUse {
		return 0, os.ErrClosed
	}
	read := 0
	for read < len(p) && off < t.size {
		if t.reopen != nil {
			if err := t.loadLocked(off / textBlockBytes); err != nil {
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

func (t *Text) openLocked() error {
	if t.reopen == nil {
		return os.ErrClosed
	}
	f, err := t.reopen()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fseffect.ErrSymlink) {
			return ErrTextChanged
		}
		return err
	}
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return ErrTextChanged
	}
	t.file = f
	return nil
}

func (t *Text) loadLocked(at int64) error {
	if t.state != textInUse {
		return os.ErrClosed
	}
	if at == t.at && t.block != nil {
		return nil
	}
	if t.file == nil {
		return os.ErrClosed
	}
	start := at * textBlockBytes
	block := make([]byte, textBlockCap(t.size-start, true))
	if _, err := t.file.ReadAt(block, start); errors.Is(err, io.EOF) || (err == nil && sha256.Sum256(block) != t.blocks[at]) {
		return ErrTextChanged
	} else if err != nil {
		return err
	}
	t.block, t.at = block, at
	return nil
}

func (t *Text) dropResourcesLocked() error {
	t.block = nil
	t.at = -1
	if t.file == nil {
		return nil
	}
	err := t.file.Close()
	t.file = nil
	return err
}

// Bytes returns a copy of the whole text.
func (t *Text) Bytes() ([]byte, error) {
	if t == nil {
		return nil, nil
	}
	data := make([]byte, t.size)
	if _, err := t.ReadAt(data, 0); err != nil {
		return nil, err
	}
	return data, nil
}

// Retain records another active user of the text. Transitioning from
// released to in-use reopens the backing file before updating the reference
// count, returning any reopen error or os.ErrClosed if permanently closed.
func (t *Text) Retain() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == textClosed {
		return os.ErrClosed
	}
	if t.state == textReleased && t.reopen != nil && t.file == nil {
		if err := t.openLocked(); err != nil {
			return err
		}
	}
	t.refs++
	t.state = textInUse
	return nil
}

// Release drops one active user. When the last user leaves a file-backed text,
// it closes the file descriptor and drops any cached block regardless of size.
func (t *Text) Release() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != textInUse {
		return nil
	}
	if t.refs > 0 {
		t.refs--
	}
	if t.refs > 0 {
		return nil
	}
	t.state = textReleased
	if t.reopen == nil {
		return nil
	}
	return t.dropResourcesLocked()
}

// Released reports whether no active users remain (either released or closed).
func (t *Text) Released() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state != textInUse
}

// Close permanently closes the text, releasing any file descriptor and cached
// bytes. Subsequent ReadAt and Retain calls return os.ErrClosed.
func (t *Text) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state = textClosed
	t.refs = 0
	t.reopen = nil
	return t.dropResourcesLocked()
}
