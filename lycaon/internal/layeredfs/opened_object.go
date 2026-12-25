package layeredfs

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

// MaxObservedDigestBytes bounds the content hashed to identify one observed file.
const MaxObservedDigestBytes int64 = 4 << 20

// openedObject is the file behind a read handle, which can differ from the file now at its path.
type openedObject struct {
	content interface {
		io.ReaderAt
		Stat() (os.FileInfo, error)
	}
	info os.FileInfo
}

func statOpenedObject(content ReadSeekCloser) *openedObject {
	statable, ok := content.(interface {
		io.ReaderAt
		Stat() (os.FileInfo, error)
	})
	if !ok {
		return nil
	}
	info, err := statable.Stat()
	if err != nil {
		return nil
	}
	return &openedObject{content: statable, info: info}
}

// describe records which version a read came from. A file that changed since the read began gets no digest.
func (o *openedObject) describe(ev *ObservationEvent) {
	if o == nil {
		return
	}
	observed := fspath.ObserveFile(o.info)
	ev.Size = o.info.Size()
	ev.ModTimeNS = o.info.ModTime().UnixNano()
	ev.Ino, ev.Dev = observed.Identity.Inode, observed.Identity.Device
	if ev.Size > MaxObservedDigestBytes {
		return
	}
	hash := sha256.New()
	if n, err := io.Copy(hash, io.NewSectionReader(o.content, 0, ev.Size)); err != nil || n != ev.Size {
		return
	}
	after, err := o.content.Stat()
	if err != nil || after.Size() != ev.Size || !after.ModTime().Equal(o.info.ModTime()) || fspath.ObserveFile(after) != observed {
		return
	}
	ev.SHA256 = hex.EncodeToString(hash.Sum(nil))
}
