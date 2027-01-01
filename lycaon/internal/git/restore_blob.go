package git

import (
	"hash"

	"github.com/lycaon/lycaon/internal/sourceblob"
)

type restoreBlobCapture struct {
	hash hash.Hash
	raw  []byte
	size int64
}

func (w *restoreBlobCapture) Write(raw []byte) (int, error) {
	w.size += int64(len(raw))
	_, _ = w.hash.Write(raw)
	if w.size <= sourceblob.MaxRevisionContentBytes {
		w.raw = append(w.raw, raw...)
	} else {
		w.raw = nil
	}
	return len(raw), nil
}
