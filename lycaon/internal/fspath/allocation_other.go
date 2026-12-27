//go:build !darwin && !linux

package fspath

import (
	"errors"
	"io/fs"
	"os"
)

func OpenAllocationEntry(string) (*os.File, error) { return nil, errors.ErrUnsupported }

func EntryAllocation(fs.FileInfo) Allocation { return Allocation{} }
