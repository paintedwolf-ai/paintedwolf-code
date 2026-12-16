package fseffect

import (
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Empty files consume directory entries too.
const maxPrivateFiles = 256

type issuedFile struct {
	pending *os.File
	info    os.FileInfo
	charge  int64
}

// PrivateFiles holds a private directory for short-lived command arguments.
// Only names issued by this instance can be removed. All entry operations use
// its directory handle, even if its public name is rebound during the session.
type PrivateFiles struct {
	closeErr  error
	mu        sync.Mutex
	root      *os.Root
	dir       string
	identity  os.FileInfo
	remaining int64
	files     map[string]issuedFile
}

// NewPrivateFiles bounds the aggregate bytes of outstanding argument files.
func NewPrivateFiles(maxBytes int64) (*PrivateFiles, error) {
	dir, err := os.MkdirTemp("", "pw-args-*")
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrPostcondition
	}
	p := &PrivateFiles{dir: dir, identity: info, remaining: maxBytes, files: make(map[string]issuedFile)}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.Join(err, p.removeDir())
	}
	held, err := root.Stat(".")
	if err != nil {
		return nil, errors.Join(err, root.Close(), p.removeDir())
	}
	if !os.SameFile(held, info) {
		return nil, errors.Join(ErrPostcondition, root.Close())
	}
	p.root = root
	return p, nil
}

// Dir identifies this collection's private directory.
func (p *PrivateFiles) Dir() string { return p.dir }

func (p *PrivateFiles) attached() error {
	current, err := os.Lstat(p.dir)
	if err != nil {
		return err
	}
	if !os.SameFile(current, p.identity) {
		return ErrPostcondition
	}
	return nil
}

// Create publishes one complete argument file, or removes its partial output.
func (p *PrivateFiles) Create(ctx context.Context, data []byte) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.root == nil {
		return "", os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(p.files) >= maxPrivateFiles || int64(len(data)) > p.remaining {
		return "", errors.New("command argument file budget exceeded")
	}
	if err := p.attached(); err != nil {
		return "", err
	}
	name := "arg-" + rand.Text()
	f, err := p.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	path := filepath.Join(p.dir, name)
	// Keep the descriptor registered even if the first identity check fails.
	// No bytes are written until identity is known. Cleanup can retry the
	// observation without ever trusting a replacement at the same path.
	charge := int64(len(data))
	p.files[path] = issuedFile{pending: f, charge: charge}
	p.remaining -= charge
	info, err := f.Stat()
	if err != nil {
		return "", errors.Join(err, p.remove(path))
	}
	p.files[path] = issuedFile{info: info, charge: charge}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close(), ctx.Err(), p.attached(), p.verify(name, info)); err != nil {
		return "", errors.Join(err, p.remove(path))
	}
	return path, nil
}

// Remove releases an issued file without following or deleting a substitute.
func (p *PrivateFiles) Remove(path string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.remove(path)
}

func (p *PrivateFiles) verify(name string, info os.FileInfo) error {
	current, err := p.root.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) {
		return ErrPostcondition
	}
	return nil
}

func (p *PrivateFiles) remove(path string) error {
	file, ok := p.files[path]
	if !ok {
		return ErrInvalidPath
	}
	var closeErr error
	if file.pending != nil {
		info, err := file.pending.Stat()
		if err != nil {
			return err
		}
		closeErr = file.pending.Close()
		file.pending = nil
		file.info = info
		p.files[path] = file
	}
	name := filepath.Base(path)
	err := p.verify(name, file.info)
	if err == nil {
		err = p.root.Remove(name)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(closeErr, err)
	}
	delete(p.files, path)
	p.remaining += file.charge
	return closeErr
}

func (p *PrivateFiles) removeDir() error {
	if err := p.attached(); err != nil {
		return err
	}
	return os.Remove(p.dir)
}

// Close retires outstanding files and only removes the original empty directory.
func (p *PrivateFiles) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.root == nil {
		return p.closeErr
	}
	var result error
	for path := range p.files {
		result = errors.Join(result, p.remove(path))
		if f := p.files[path].pending; f != nil {
			result = errors.Join(result, f.Close())
		}
	}
	clear(p.files)
	result = errors.Join(result, p.root.Close())
	p.root = nil
	p.closeErr = errors.Join(result, p.removeDir())
	return p.closeErr
}
