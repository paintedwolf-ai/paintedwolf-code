//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

// ReplaceChild puts the prepared entry staged at name, where the caller last saw
// was. When name holds something else by then, that stays and the error is
// ErrPredicateChanged. The caller makes the directory durable.
func ReplaceChild(dir *os.Root, staged, name string, was Occupant) error {
	return withHeldChild(dir, name, func(parent *openedParent) error {
		if !fspath.DirectChild(staged) {
			return ErrInvalidPath
		}
		published, _, err := exchangeExpected(parent, staged, was, nil)
		if err == nil && !published || errors.Is(err, errStagedGone) {
			return errors.Join(ErrPredicateChanged, err)
		}
		return err
	})
}

// RemoveChild removes name, where the caller last saw was, by way of the free
// name aside. When name holds something else by then, that stays and the error is
// ErrPredicateChanged; when it is free by then, it is removed already. The caller
// makes the directory durable.
func RemoveChild(dir *os.Root, aside, name string, was Occupant) error {
	return withHeldChild(dir, name, func(parent *openedParent) error {
		if !fspath.DirectChild(aside) {
			return ErrInvalidPath
		}
		err := moveAside(parent.fd, name, aside)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return err
		}
		came, err := occupantAt(parent, aside, nil)
		if err == nil && came == was && !was.Type.IsDir() {
			return unix.Unlinkat(parent.fd, aside, 0)
		}
		if back := renameNoReplace(parent.fd, aside, parent.fd, name); errors.Is(back, unix.EEXIST) && err == nil {
			// Saved once more meanwhile, which supersedes the one set aside.
			return errors.Join(ErrPredicateChanged, unix.Unlinkat(parent.fd, aside, 0))
		} else if back != nil {
			return keptAside(parent, aside, "", back)
		}
		return errors.Join(ErrPredicateChanged, err)
	})
}

// publishLink puts a prepared link at the target's name.
func publishLink(dir *os.Root, staged, name string, check func() error) error {
	return withHeldChild(dir, name, func(parent *openedParent) error {
		if check == nil {
			_, err := renameOver(parent, staged)
			return err
		}
		_, err := publishCompared(parent, staged, nil, check)
		return err
	})
}

func withHeldChild(dir *os.Root, name string, use func(*openedParent) error) error {
	if !fspath.DirectChild(name) {
		return ErrInvalidPath
	}
	held, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = held.Close() }()
	return use(&openedParent{fd: int(held.Fd()), name: name, rootPath: dir.Name()})
}

// publishCompared puts the staged entry at the parent's name after check has
// accepted what lies there. A rename does not tell what it replaces, so the two
// names are exchanged, and what comes out is compared with what lay there before
// the check. Something newer goes back, and check then decides about it.
// When the replacement landed but removing the replaced entry failed, it returns
// the remainder's path and nil error so the landed save is reported as done.
func publishCompared(parent *openedParent, staged string, buffer []byte, check func() error) (string, error) {
	for {
		was, err := occupantAt(parent, parent.name, buffer)
		if err != nil {
			return "", err
		}
		if err := check(); err != nil {
			return "", err
		}
		// The check may itself have set the old entry aside.
		if _, err := stampAt(parent.fd, parent.name); errors.Is(err, unix.ENOENT) {
			was = Occupant{}
		}
		published, remainder, err := exchangeExpected(parent, staged, was, buffer)
		if errors.Is(err, errStagedGone) {
			if changed := check(); changed != nil {
				return "", changed
			}
			return "", errors.Join(ErrPredicateChanged, err)
		}
		if published || err != nil {
			return remainder, err
		}
	}
}

// exchangeExpected publishes staged over exactly was. It reports false when the
// name held something else, which then lies there again.
func exchangeExpected(parent *openedParent, staged string, was Occupant, buffer []byte) (bool, string, error) {
	if !was.Exists {
		err := renameNoReplace(parent.fd, staged, parent.fd, parent.name)
		if errors.Is(err, unix.EEXIST) {
			return false, "", nil
		}
		if err != nil {
			return false, "", fmt.Errorf("commit exclusive create: %w", err)
		}
		return true, "", nil
	}
	if was.Type.IsDir() {
		// An exchange would put a file over the folder. Only its name, once free,
		// may be taken.
		err := renameNoReplace(parent.fd, staged, parent.fd, parent.name)
		if errors.Is(err, unix.EEXIST) {
			now, lookErr := occupantAt(parent, parent.name, buffer)
			if lookErr != nil || !now.Type.IsDir() {
				return false, "", lookErr
			}
			err = unix.EISDIR
		}
		if err != nil {
			return false, "", fmt.Errorf("commit replacement: %w", err)
		}
		return true, "", nil
	}
	ours, err := stampAt(parent.fd, staged)
	if err != nil {
		return false, "", err
	}
	err = renameExchange(parent.fd, staged, parent.fd, parent.name)
	switch {
	case err == nil:
	case errors.Is(err, unix.ENOENT):
		return false, "", nil
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
		return exchangeWithoutSwap(parent, staged, was, buffer)
	default:
		return false, "", fmt.Errorf("commit replacement: %w", err)
	}
	came, err := occupantAt(parent, staged, buffer)
	if err != nil || came != was {
		return false, "", errors.Join(err, putBack(parent, staged, ours))
	}
	if err := unlinkAside(parent.fd, staged); err != nil && !errors.Is(err, unix.ENOENT) {
		return true, filepath.Join(parent.rootPath, parent.rel, staged), nil
	}
	return true, "", nil
}

func renameOver(parent *openedParent, staged string) (bool, error) {
	if err := unix.Renameat(parent.fd, staged, parent.fd, parent.name); err != nil {
		return false, fmt.Errorf("commit replacement: %w", err)
	}
	return true, nil
}

// onExchangeFallbackAside runs in tests immediately after exchangeWithoutSwap
// moves the old entry aside and before it publishes the replacement.
var onExchangeFallbackAside func()

// unlinkAside removes the aside/replaced entry; overridden in tests to inject unlink failure.
var unlinkAside = func(fd int, name string) error {
	return unix.Unlinkat(fd, name, 0)
}

// InjectAsideUnlinkFailureForTest forces compared replacements onto the
// non-exchange fallback where only the final unlink of the earlier version
// fails, leaving Result.Remainder set. Only callable from tests.
func InjectAsideUnlinkFailureForTest() func() {
	if !testing.Testing() {
		panic("InjectAsideUnlinkFailureForTest called outside tests")
	}
	origExchange := renameExchange
	origUnlink := unlinkAside
	renameExchange = func(int, string, int, string) error { return unix.ENOTSUP }
	unlinkAside = func(int, string) error { return unix.EPERM }
	return func() {
		renameExchange = origExchange
		unlinkAside = origUnlink
	}
}

// moveAside atomically moves name to the unused staging name aside without
// unlinking name if another program replaces it.
func moveAside(fd int, name, aside string) error {
	err := renameExclusive(fd, name, fd, aside)
	if errors.Is(err, ErrUnsupported) {
		return unix.Renameat(fd, name, fd, aside)
	}
	return err
}

// exchangeWithoutSwap replaces was with staged on volumes without atomic
// exchange. Moving name aside first ensures a save made in the last moment is
// never overwritten; publishing staged with renameNoReplace ensures a save
// made during the brief free-name window is never overwritten either.
func exchangeWithoutSwap(parent *openedParent, staged string, was Occupant, buffer []byte) (bool, string, error) {
	aside, err := unusedRemoveName(parent)
	if err != nil {
		return false, "", err
	}
	asidePath := filepath.Join(parent.rootPath, parent.rel, aside)
	directory, err := fspath.EntryIdentityAt(parent.fd, ".")
	if err != nil {
		return false, "", err
	}
	held := holdStaging(directory, aside)
	defer held.retire()
	if err := moveAside(parent.fd, parent.name, aside); errors.Is(err, unix.ENOENT) {
		return false, "", nil
	} else if err != nil {
		return false, "", fmt.Errorf("commit replacement: %w", err)
	}
	if onExchangeFallbackAside != nil {
		onExchangeFallbackAside()
	}
	came, err := occupantAt(parent, aside, buffer)
	if err != nil || came != was {
		if back := renameNoReplace(parent.fd, aside, parent.fd, parent.name); errors.Is(back, unix.EEXIST) && err == nil {
			// Saved once more meanwhile, which supersedes the one set aside.
			if unlinkErr := unlinkAside(parent.fd, aside); unlinkErr != nil && !errors.Is(unlinkErr, unix.ENOENT) {
				return false, "", fmt.Errorf("remove the superseded earlier version at %s: %w", asidePath, unlinkErr)
			}
			return false, "", nil
		} else if back != nil {
			return false, "", errors.Join(err, keptAside(parent, aside, "", back))
		}
		return false, "", err
	}
	if err := renameNoReplace(parent.fd, staged, parent.fd, parent.name); err == nil {
		if unlinkErr := unlinkAside(parent.fd, aside); unlinkErr != nil && !errors.Is(unlinkErr, unix.ENOENT) {
			return true, asidePath, nil
		}
		return true, "", nil
	} else if errors.Is(err, unix.EEXIST) {
		// Another program saved at name while it was briefly free; keep that save
		// and drop the superseded old version.
		if unlinkErr := unlinkAside(parent.fd, aside); unlinkErr != nil && !errors.Is(unlinkErr, unix.ENOENT) {
			return false, "", fmt.Errorf("remove the superseded earlier version at %s: %w", asidePath, unlinkErr)
		}
		return false, "", nil
	} else {
		if back := renameNoReplace(parent.fd, aside, parent.fd, parent.name); back != nil {
			return false, "", errors.Join(err, keptAside(parent, aside, "", back))
		}
		return false, "", fmt.Errorf("commit replacement: %w", err)
	}
}

// putBack returns another program's entry from staged to the name, where ours
// lies. Each exchange shows what lay at the name. If that is not what was put
// there last, the program saved again: its latest save stays there, and the one
// it superseded is removed.
func putBack(parent *openedParent, staged string, ours string) error {
	keep := func(err error) error { return keptAside(parent, staged, ours, err) }
	atName := ours
	for {
		newer, err := stampAt(parent.fd, staged)
		if err != nil {
			return keep(err)
		}
		if err := renameExchange(parent.fd, staged, parent.fd, parent.name); errors.Is(err, unix.ENOENT) {
			// The name was freed meanwhile, and ours with it.
			if err := renameNoReplace(parent.fd, staged, parent.fd, parent.name); errors.Is(err, unix.EEXIST) {
				continue
			} else if err != nil {
				return keep(err)
			}
			return errStagedGone
		} else if err != nil {
			return keep(err)
		}
		came, err := stampAt(parent.fd, staged)
		switch {
		case err != nil:
			return keep(err)
		case came == ours:
			return nil
		case came == atName:
			if err := unix.Unlinkat(parent.fd, staged, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return errors.Join(errStagedGone, fmt.Errorf("remove the superseded save: %w", err))
			}
			return errStagedGone
		}
		atName = newer
	}
}

// keptAside says what the two names hold after cause ended a return to the name.
// ours is the stamp of the host's own new content, or "" where there is none. A
// staged name that holds only that again is no loss, and the caller clears it.
func keptAside(parent *openedParent, staged, ours string, cause error) error {
	beside, err := stampAt(parent.fd, staged)
	if errors.Is(err, unix.ENOENT) || err == nil && beside == ours {
		return errors.Join(ErrPredicateChanged, cause)
	}
	atName, nameErr := stampAt(parent.fd, parent.name)
	state := fmt.Sprintf("%s and %s hold different versions", parent.name, staged)
	switch {
	case err != nil || nameErr != nil && !errors.Is(nameErr, unix.ENOENT):
		state = fmt.Sprintf("it is not known which version is %s and which is %s", parent.name, staged)
	case nameErr != nil:
		state = fmt.Sprintf("%s is gone, and its newer version is %s", parent.name, staged)
	case atName == ours:
		state = fmt.Sprintf("%s holds the new content, and the version the other program saved is %s", parent.name, staged)
	}
	return fmt.Errorf("%w: %s: %w", errKeptAside, state, cause)
}

// occupantAt looks at name without following a link.
func occupantAt(parent *openedParent, name string, buffer []byte) (Occupant, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parent.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return Occupant{}, nil
		}
		return Occupant{}, err
	}
	stamped := func(kind os.FileMode) Occupant {
		return Occupant{Exists: true, Type: kind, stamp: stampOf(&st)}
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		text, err := readLinkAt(parent.fd, name)
		if err != nil {
			return Occupant{}, err
		}
		digest := sha256.Sum256([]byte(text))
		return Occupant{Exists: true, Type: os.ModeSymlink, SHA256: hex.EncodeToString(digest[:])}, nil
	case unix.S_IFDIR:
		return stamped(os.ModeDir), nil
	case unix.S_IFREG:
	default:
		return stamped(os.ModeIrregular), nil
	}
	fd, err := openLeafReadAt(parent.fd, name)
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		return stamped(0), nil
	}
	if err != nil {
		return Occupant{}, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	content := sha256.New()
	if _, err := io.CopyBuffer(content, struct{ io.Reader }{file}, buffer); err != nil {
		return Occupant{}, err
	}
	return Occupant{Exists: true, SHA256: hex.EncodeToString(content.Sum(nil))}, nil
}

// stampAt tells an entry from another one and from itself after a later write.
func stampAt(fd int, name string) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return "", err
	}
	return stampOf(&st), nil
}

func stampOf(st *unix.Stat_t) string {
	return fmt.Sprintf("%d:%d:%d:%d", deviceID(st), st.Ino, st.Size, unix.TimespecToNsec(st.Mtim))
}
