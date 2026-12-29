package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// contentOpen is the one door through which a materialized path reads file content, so a clone
// preparation and an unchanged file at capture can be shown to read nothing.
var contentOpen = func(path string) (*os.File, error) {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	file, err := fseffect.OpenReadChild(parent, filepath.Base(path))
	if errors.Is(err, fseffect.ErrSymlink) {
		return nil, layeredfs.ErrSourceChangedDuringCapture
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = layeredfs.ErrSourceChangedDuringCapture
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// contentMeter counts content bytes read through the door.
type contentMeter struct{ read atomic.Int64 }

func (m *contentMeter) hashFile(ctx context.Context, path string) (string, int64, error) {
	f, err := contentOpen(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, contextio.Reader{Context: ctx, Source: f})
	m.read.Add(n)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (m *contentMeter) readFile(path string) ([]byte, error) {
	f, err := contentOpen(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(f)
	m.read.Add(int64(len(raw)))
	return raw, err
}

// copyFile streams at most limit bytes from src into a new dst when limit is positive.
func (m *contentMeter) copyFile(ctx context.Context, src, dst string, mode os.FileMode, limit int64) (int64, error) {
	in, err := contentOpen(src)
	if err != nil {
		return 0, err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return 0, err
	}
	n, copyErr := copyData(ctx, in, out, limit)
	m.read.Add(n)
	return n, errors.Join(copyErr, out.Close())
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
