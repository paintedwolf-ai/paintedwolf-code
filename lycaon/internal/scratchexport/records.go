package scratchexport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// maxRecordBytes bounds every export record on write and on read, so a record
// that was written can always be read back.
const maxRecordBytes = 4 << 20

var (
	errRecordOversize   = fmt.Errorf("export record exceeds %d bytes", maxRecordBytes)
	errRecordUnreadable = errors.New("export record is unreadable")
)

func writeRecord(metaRoot, rel string, record any, noReplace bool) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode export record: %w", err)
	}
	if len(raw) > maxRecordBytes {
		return errRecordOversize
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location:  fseffect.Location{Root: metaRoot, Rel: filepath.FromSlash(rel)},
		Source:    bytes.NewReader(raw),
		Mode:      0o600,
		DirMode:   0o700,
		NoReplace: noReplace,
	})
	return err
}

// readRecord decodes one record. A missing record is not found; a record that
// is present and cannot be decoded is an error.
func readRecord(metaRoot, rel string, record any) (bool, error) {
	root, err := fseffect.OpenReadRoot(metaRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.FromSlash(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err != nil {
		return false, err
	}
	if len(raw) > maxRecordBytes {
		return false, fmt.Errorf("%w: %w", errRecordUnreadable, errRecordOversize)
	}
	if err := json.Unmarshal(raw, record); err != nil {
		return false, fmt.Errorf("%w: %w", errRecordUnreadable, err)
	}
	return true, nil
}

func removeRecord(metaRoot, rel string) error {
	err := fseffect.Remove(fseffect.RemoveRequest{
		Location: fseffect.Location{Root: metaRoot, Rel: filepath.FromSlash(rel)},
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
