package recovery

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// ErrRecordUnreadable reports a record of started programs or mounts that cannot be
// read, so nobody knows what of it still runs.
var ErrRecordUnreadable = errors.New("a record of started programs or mounts cannot be read")

const recordBootMark = ".boot-"

// MarkRecordBoot names the boot in which a record is written, in a file beside it
// whose name says it all. So a record that cannot be read later still tells whether
// what it named can run. It comes before the record: a mark is never older.
func MarkRecordBoot(record, boot string) error {
	if boot == "" {
		return nil
	}
	mark := record + recordBootMark + url.PathEscape(boot)
	if _, err := os.Lstat(mark); err == nil {
		return nil
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(mark), Source: bytes.NewReader(nil), Mode: 0o600,
	}); err != nil {
		return err
	}
	return removeBootMarks(record, filepath.Base(mark))
}

// ForgetRecord removes a record and the mark of its boot.
func ForgetRecord(record string) error {
	if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return removeBootMarks(record, "")
}

// OutlivedRecord decides about a record that could not be read, for the reason err.
// Nothing of a boot before this one runs any more, so it is as if the record were not
// there. Otherwise it returns ErrRecordUnreadable, and a record without a mark gets
// this boot's: it is no younger.
func OutlivedRecord(record, boot string, err error) error {
	marks, listErr := bootMarks(record)
	if listErr == nil && boot != "" {
		if len(marks) == 0 {
			listErr = MarkRecordBoot(record, boot)
		} else if !containsBoot(marks, boot) {
			return nil
		}
	}
	return errors.Join(fmt.Errorf("%w: %s: %w", ErrRecordUnreadable, filepath.Base(record), err), listErr)
}

func containsBoot(marks []string, boot string) bool {
	for _, mark := range marks {
		if strings.HasSuffix(mark, recordBootMark+url.PathEscape(boot)) {
			return true
		}
	}
	return false
}

func bootMarks(record string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(record))
	if err != nil {
		return nil, err
	}
	var marks []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), filepath.Base(record)+recordBootMark) {
			marks = append(marks, entry.Name())
		}
	}
	return marks, nil
}

func removeBootMarks(record, except string) error {
	marks, err := bootMarks(record)
	if err != nil {
		return err
	}
	for _, mark := range marks {
		if mark == except {
			continue
		}
		if err := os.Remove(filepath.Join(filepath.Dir(record), mark)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
