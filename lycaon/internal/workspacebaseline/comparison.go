package workspacebaseline

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/sourceblob"
)

// Survey separates recorded changes from paths whose earlier contents cannot be proved.
type Survey struct {
	Changed  []Change
	Unproven error
}

// A live list leaves large bodies alone. Sealing and disposal must check those too.
type comparison struct {
	root        *os.Root
	verifyLarge bool
	unproven    error
	buffer      []byte
}

func (c *comparison) change(ctx context.Context, rel string, before File) (ChangeKind, error) {
	after, err := c.root.Lstat(rel)
	if pathGone(err) {
		return ChangeDeleted, nil
	}
	if err != nil {
		return "", err
	}
	if after.IsDir() {
		return ChangeDeleted, nil
	}
	if uint32(after.Mode()) != before.Mode {
		return ChangeModified, nil
	}
	if after.Mode()&os.ModeSymlink != 0 {
		target, err := c.root.Readlink(rel)
		if err != nil {
			return "", err
		}
		if target != before.LinkTarget {
			return ChangeModified, nil
		}
		return "", nil
	}
	if after.Size() != before.Size || after.ModTime().UnixNano() != before.MtimeNano {
		return ChangeModified, nil
	}
	if !after.Mode().IsRegular() {
		return "", nil
	}
	if before.SHA256 == "" {
		if c.unproven == nil {
			c.unproven = fmt.Errorf("baseline has no content digest for %q", rel)
		}
		return "", nil
	}
	if !c.verifyLarge && before.Size > MaxContentBytes {
		return "", nil
	}
	digest, err := c.digest(ctx, rel, after)
	if err != nil {
		return "", err
	}
	if digest != before.SHA256 {
		return ChangeModified, nil
	}
	return "", nil
}

// A replacement during the read invalidates the comparison, even when its size matches.
func (c *comparison) digest(ctx context.Context, rel string, before os.FileInfo) (string, error) {
	file, err := c.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	same := func(info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !os.SameFile(before, info) || before.Mode() != info.Mode() || before.Size() != info.Size() || !before.ModTime().Equal(info.ModTime()) {
			return sourceblob.ErrFileChanged
		}
		return nil
	}
	if err := same(file.Stat()); err != nil {
		return "", err
	}
	if c.buffer == nil {
		c.buffer = make([]byte, 128<<10)
	}
	digest, err := digestFile(ctx, file, c.buffer)
	if err != nil {
		return "", err
	}
	if err := same(c.root.Lstat(rel)); err != nil {
		return "", err
	}
	return digest, nil
}
