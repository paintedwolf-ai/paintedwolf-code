package privategit

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync/atomic"
)

// EntryKind names what a worker's repository holds too many of.
type EntryKind string

const (
	EntriesRefs         EntryKind = "refs"
	EntriesRefNameParts EntryKind = "ref_name_parts"
	EntriesLooseObjects EntryKind = "loose_objects"
	EntriesPackFiles    EntryKind = "pack_files"
)

const (
	maxLooseRefEntries    = 200_000
	maxRefNameParts       = 64
	maxLooseObjectEntries = 2_000_000
	maxPackEntries        = 100_000
)

// TooManyEntriesError refuses to read a repository with more entries of one kind than Limit.
type TooManyEntriesError struct {
	Kind  EntryKind
	Limit int
}

func (e *TooManyEntriesError) Error() string {
	return fmt.Sprintf("privategit: repository holds more than %d %s", e.Limit, e.Kind)
}

// entryBudget bounds how many folder entries reading one repository takes in.
type entryBudget struct {
	of    EntryKind
	limit int
	seen  atomic.Int64
}

func (b *entryBudget) exceeded() error { return &TooManyEntriesError{Kind: b.of, Limit: b.limit} }

// list returns folder's entries, stopping as soon as the budget is used up.
func (b *entryBudget) list(folder *os.Root) ([]fs.DirEntry, error) {
	dir, err := folder.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	var entries []fs.DirEntry
	for {
		next, err := dir.ReadDir(1024)
		entries = append(entries, next...)
		if b.seen.Add(int64(len(next))) > int64(b.limit) {
			return nil, b.exceeded()
		}
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
