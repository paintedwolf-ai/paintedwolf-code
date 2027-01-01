package settingsoverlay

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"gopkg.in/yaml.v3"
)

// DeviceFileRepairError refuses a save over a settings file the host cannot
// read: saving would replace what the person wrote.
type DeviceFileRepairError struct {
	Path string
	Err  error
}

func (e *DeviceFileRepairError) Error() string {
	return fmt.Sprintf("%s cannot be read, and saving would replace it: %v", e.Path, e.Err)
}

func (e *DeviceFileRepairError) Unwrap() error { return e.Err }

// errSavedMeanwhile reports that the file changed after it was read for a save.
var errSavedMeanwhile = errors.New("the settings file changed meanwhile")

// DeviceFile is one settings file of this device. The file holds the settings:
// every use reads it, so an edit by hand counts at once and a save never puts
// back what it replaced. While the file cannot be read, what it said last holds.
type DeviceFile[T any] struct {
	path   string
	decode func([]byte) (T, error)
	// saving orders saves of this process, which keeps them from redoing each other.
	saving sync.Mutex

	mu    sync.Mutex
	text  []byte
	value *T
}

// OpenDeviceFile reads the file at path, which may be absent.
func OpenDeviceFile[T any](path string, decode func([]byte) (T, error)) (*DeviceFile[T], error) {
	f := &DeviceFile[T]{path: path, decode: decode}
	if _, _, err := f.read(); err != nil {
		return nil, err
	}
	return f, nil
}

// Path is where the file lies.
func (f *DeviceFile[T]) Path() string { return f.path }

// Load returns the settings in the file, or nil while there is none. Callers
// share the value and must not change it.
func (f *DeviceFile[T]) Load() *T {
	if f == nil {
		return nil
	}
	value, _, err := f.read()
	if err != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.value
	}
	return value
}

// Read is Load for a caller that must know when the file cannot be read.
func (f *DeviceFile[T]) Read() (*T, error) {
	value, _, err := f.read()
	return value, err
}

func (f *DeviceFile[T]) read() (*T, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	text, err := os.ReadFile(f.path) // #nosec G304 -- host settings path
	if errors.Is(err, os.ErrNotExist) {
		f.value, f.text = nil, nil
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if f.value != nil && bytes.Equal(text, f.text) {
		return f.value, text, nil
	}
	value, err := f.decode(text)
	if err != nil {
		return nil, nil, err
	}
	f.value, f.text = &value, text
	return f.value, text, nil
}

// Update saves what change makes of the settings in the file, or nothing when
// it returns nil. When another program saves the file meanwhile, change runs
// again on what that program wrote, so it must do nothing but compute.
func (f *DeviceFile[T]) Update(change func(current *T) (*T, error)) error {
	f.saving.Lock()
	defer f.saving.Unlock()
	for {
		current, text, err := f.read()
		if err != nil {
			return &DeviceFileRepairError{Path: f.path, Err: err}
		}
		next, err := change(current)
		if err != nil || next == nil {
			return err
		}
		data, err := yaml.Marshal(next)
		if err != nil {
			return err
		}
		_, err = fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.PathLocation(f.path),
			Source:   bytes.NewReader(data),
			Mode:     0o600,
			DirMode:  0o700,
			BeforeCommit: func(fseffect.Target, fseffect.Result) error {
				now, err := os.ReadFile(f.path)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if (err == nil) != (current != nil) || !bytes.Equal(now, text) {
					return errSavedMeanwhile
				}
				return nil
			},
		})
		if !errors.Is(err, errSavedMeanwhile) {
			return err
		}
	}
}
