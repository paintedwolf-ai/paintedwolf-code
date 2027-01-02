package fseffect

import "errors"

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
	for _, replacement := range staged {
		if replacement == nil || replacement.handText == nil || replacement.attempted {
			continue
		}
		if text, ok := replacement.handText(); ok {
			drives[text.device] = append(drives[text.device], text)
		}
	}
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
	for _, replacement := range staged {
		if replacement == nil || replacement.close == nil || replacement.attempted {
			return errNotPublishable
		}
		if _, err := replacement.commit(folders.handOver); err != nil {
			return err
		}
	}
	return folders.flush()
}

var errNotPublishable = errors.New("replacement is no longer publishable")
