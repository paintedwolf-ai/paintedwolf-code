package git

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// indexLock holds Git's own lock on a checkout's index, so no other Git changes
// it between the copy a change is prepared in and the copy that replaces it.
type indexLock struct {
	indexClaim
	records string
}

// indexClaim is written down before its lock is taken, so a lock whose process
// ended can be given back at the next start. The token is all the lock file
// holds and tells it from the lock of any other program.
type indexClaim struct {
	Index  string                `json:"index"`
	Token  string                `json:"token"`
	Holder osprocess.Incarnation `json:"holder"`
}

func (c indexClaim) lockPath() string { return c.Index + ".lock" }

// stagedPath is where a file is written before it gets its name in one step.
func (c indexClaim) stagedPath() string { return c.Index + "." + c.Token }

func (c indexClaim) recordName() string { return c.Token + ".json" }

func lockIndex(records, dir string) (*indexLock, error) {
	if records == "" {
		return nil, errors.New("no place to record a lock on the index")
	}
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return nil, ErrNotRepository
	}
	claim := indexClaim{Index: filepath.Join(repo.GitDir, "index"), Token: rand.Text()}
	claim.Holder, _ = osprocess.IncarnationOf(os.Getpid())
	raw, err := json.Marshal(claim)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(records, 0o700); err != nil {
		return nil, err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: records, Rel: claim.recordName()}, Source: bytes.NewReader(raw), Mode: 0o600, DirMode: 0o700,
	}); err != nil {
		return nil, fmt.Errorf("record the lock on the index: %w", err)
	}
	lock := &indexLock{indexClaim: claim, records: records}
	if err := lock.take(); err != nil {
		lock.release()
		return nil, fmt.Errorf("lock the index: %w", err)
	}
	return lock, nil
}

// take makes the lock together with its token, so it is never found empty.
func (c indexClaim) take() error {
	if err := os.WriteFile(c.stagedPath(), []byte(c.Token), 0o600); err != nil {
		return err
	}
	err := os.Link(c.stagedPath(), c.lockPath())
	if err == nil {
		return os.Remove(c.stagedPath())
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	// A volume without hard links: a process that ends between these two calls
	// leaves an empty lock, which nobody can tell from Git's own.
	file, err := os.OpenFile(c.lockPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(c.Token)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(c.lockPath()))
	}
	return nil
}

// giveBack removes what this claim made, and never the lock of anybody else.
func (c indexClaim) giveBack() error {
	err := removeIfThere(c.stagedPath())
	held, readErr := os.ReadFile(c.lockPath())
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return err
		}
		return errors.Join(err, readErr)
	}
	if string(held) == c.Token {
		err = errors.Join(err, removeIfThere(c.lockPath()))
	}
	return err
}

func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// release gives the lock back. Its record stays when that fails, for the next
// start.
func (l *indexLock) release() {
	err := l.giveBack()
	if err == nil {
		err = removeIfThere(filepath.Join(l.records, l.recordName()))
	}
	if err != nil {
		slog.Warn("lock on the git index not given back", "index", l.Index, "err", err)
	}
}

// GiveBackIndexLocks removes the locks this program left on an index when it
// was ended by force. A lock whose process still runs stays. A repository that
// can't be reached now keeps its record for a later start.
func (m *gitCommitManager) GiveBackIndexLocks(ctx context.Context) {
	entries, err := os.ReadDir(m.lockRecords)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "records of git index locks unread", "err", err)
	}
	for _, entry := range entries {
		token, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		claim, err := readIndexClaim(filepath.Join(m.lockRecords, entry.Name()))
		if err == nil && claim.Token != token {
			err = errors.New("the record names another lock")
		}
		if err == nil && !claim.Holder.Ended() {
			continue
		}
		if err == nil {
			_, err = os.Stat(filepath.Dir(claim.Index))
		}
		if err != nil {
			slog.WarnContext(ctx, "lock on the git index not given back", "record", entry.Name(), "err", err)
			continue
		}
		(&indexLock{indexClaim: claim, records: m.lockRecords}).release()
	}
}

func readIndexClaim(path string) (indexClaim, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return indexClaim{}, err
	}
	var claim indexClaim
	return claim, json.Unmarshal(raw, &claim)
}

// copyTo writes the current index to path; a repository without one starts empty.
func (l *indexLock) copyTo(path string) error {
	return copyIndexFile(l.Index, path)
}

// copyIndexFile keeps the time of the index: Git reads the files again that
// are not older than it, and a newer copy would hide an edit made just before.
func copyIndexFile(index, path string) error {
	source, err := os.Open(index)
	if os.IsNotExist(err) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	current, err := io.ReadAll(source)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, current, 0o600); err != nil {
		return err
	}
	return os.Chtimes(path, time.Time{}, info.ModTime())
}

// replaceWith makes the index at path the checkout's index, with its time.
func (l *indexLock) replaceWith(path string) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(l.Index); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := copyIndexFile(path, l.stagedPath()); err != nil {
		return err
	}
	if err := os.Chmod(l.stagedPath(), mode); err != nil {
		return err
	}
	return os.Rename(l.stagedPath(), l.Index)
}
