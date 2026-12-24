//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

func displacedName(name, exchange string) string {
	sum := sha256.Sum256([]byte(exchange))
	return "." + name + "." + hex.EncodeToString(sum[:12]) + ".displaced"
}

func holdBeside(parent *openedParent, name string) (stagingHold, error) {
	directory, err := parentDirectoryIdentity(parent)
	if err != nil {
		return stagingHold{}, err
	}
	return holdStaging(directory, name), nil
}

// nameForExchange gives a finished staged entry the name SettleExchange looks
// for. The returned function ends its hold once the entry is gone.
func nameForExchange(parent *openedParent, staged, exchange string) (string, func(), error) {
	if exchange == "" {
		return staged, func() {}, nil
	}
	name := displacedName(parent.name, exchange)
	hold, err := holdBeside(parent, name)
	if err != nil {
		return staged, func() {}, err
	}
	err = renameNoReplace(parent.fd, staged, parent.fd, name)
	if err == nil {
		return name, hold.retire, nil
	}
	hold.abandon()
	if exclusiveRenameUnavailable(err) {
		// Such a volume has no exchange either.
		return staged, func() {}, nil
	}
	return staged, func() {}, fmt.Errorf("name staged file: %w", err)
}

// SettleExchange ends a replacement that a stop cut short between the exchange
// of names and the look at what came out. written and replaced are the digests the
// caller recorded: of its own files, and of what they were to replace. Those are
// removed. Another program's save goes back to its place if a written file stands
// there; if a newer one does, it stays beside it and the error names it.
func SettleExchange(loc Location, exchange string, written, replaced []string) error {
	parent, err := openParent(loc, false, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.close()
	staged := displacedName(parent.name, exchange)
	held, err := noteEntry(parent.fd, staged)
	if err != nil || !held.present {
		return err
	}
	digest, err := entryDigest(parent.fd, staged, held)
	if err != nil {
		return err
	}
	if slices.Contains(written, digest) || slices.Contains(replaced, digest) {
		return errors.Join(unix.Unlinkat(parent.fd, staged, 0), fsyncFD(parent.fd))
	}
	current, err := noteEntry(parent.fd, parent.name)
	if err != nil {
		return err
	}
	if current.present {
		digest, err := entryDigest(parent.fd, parent.name, current)
		if err != nil {
			return err
		}
		if !slices.Contains(written, digest) {
			return heldAside(parent, staged, errors.New("a newer file has its name"))
		}
	}
	hold, err := holdBeside(parent, staged)
	if err != nil {
		return err
	}
	defer hold.retire()
	_, keep, err := putBack(parent, staged, current, held, nil)
	if !errors.Is(err, ErrPredicateChanged) || keep && errors.Is(err, errHeldAside) {
		return err
	}
	if !keep {
		err = unix.Unlinkat(parent.fd, staged, 0)
	} else {
		err = nil
	}
	return errors.Join(err, fsyncFD(parent.fd))
}

// entryDigest is of a file's content or a link's text; anything else has none.
func entryDigest(folder int, name string, noted entryNote) (string, error) {
	switch noted.stat.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFLNK:
		text, err := readLinkAt(folder, name)
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:]), err
	default:
		return "no digest", nil
	}
	fd, err := unix.Openat(folder, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
