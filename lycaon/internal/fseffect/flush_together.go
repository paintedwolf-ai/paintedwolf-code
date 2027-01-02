package fseffect

import (
	"errors"
	"sync"

	"golang.org/x/sync/errgroup"
)

// filesAtOnce is how many files of a batch are worked on side by side. Creating,
// naming and flushing a small file mostly waits for the file system.
const filesAtOnce = 16

// folderSync makes a folder's names stable and reports whether they now are.
type folderSync func(fd int) (stable bool, err error)

// handedText is staged text its drive has but may still cache.
type handedText struct {
	fd     int
	device uint64
	stable func()
}

// FlushTexts makes staged texts stable with one flush of each drive. It
// publishes nothing. A text it leaves out is flushed by its own commit.
func FlushTexts(staged []*Replacement) {
	drives := map[uint64][]handedText{}
	var mu sync.Mutex
	_ = eachFile(staged, func(replacement *Replacement) error {
		if replacement == nil || replacement.handText == nil || replacement.attempted {
			return nil
		}
		if text, ok := replacement.handText(); ok {
			mu.Lock()
			defer mu.Unlock()
			drives[text.device] = append(drives[text.device], text)
		}
		return nil
	})
	for _, texts := range drives {
		if flushText(texts[0].fd) != nil {
			continue
		}
		for _, text := range texts {
			text.stable()
		}
	}
}

// CommitTogether publishes replacements that nothing may rely on until all are
// stable. It flushes texts before the first name, and names before it returns.
// After an error some may be in place, and none counts as stable.
func CommitTogether(staged []*Replacement) error {
	if len(staged) == 1 {
		_, err := staged[0].Commit()
		return err
	}
	FlushTexts(staged)
	var folders folderBatch
	err := eachFile(staged, func(replacement *Replacement) error {
		if replacement == nil || replacement.close == nil || replacement.attempted {
			return errNotPublishable
		}
		_, err := replacement.commit(folders.handOver)
		return err
	})
	if err != nil {
		return err
	}
	return folders.flush()
}

// eachFile returns when every call has ended, with the first error.
func eachFile(staged []*Replacement, work func(*Replacement) error) error {
	var group errgroup.Group
	group.SetLimit(filesAtOnce)
	for _, replacement := range staged {
		group.Go(func() error { return work(replacement) })
	}
	return group.Wait()
}

var errNotPublishable = errors.New("replacement is no longer publishable")
