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
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// IndexLockedError reports a lock on the index that is not ours to remove.
type IndexLockedError struct {
	LockFile string
	// Unfinished is the process ID of the process (Git, or on Linux the command
	// supervisor that outlives Git until the tree settles) still carrying out a
	// commit for an app that is gone; the lock goes when it ends.
	Unfinished int
}

func (e *IndexLockedError) Error() string {
	if e.Unfinished != 0 {
		return fmt.Sprintf("a commit begun before the app was closed is not finished: process %d is still running it and may be waiting for a signing key", e.Unfinished)
	}
	return "unable to create '" + e.LockFile + "': file exists"
}

// indexLock holds Git's own lock on a checkout's index while a commit is made
// from a private one, and ends with the index the commit calls for.
type indexLock struct {
	indexClaim
	records string
	// did hears of every step that reached the disk.
	did func()
}

// indexClaim is written down before its lock is taken, so that the next start
// can end what a process that is gone left behind. The token is all the lock
// file holds and tells it from the lock of any other program.
type indexClaim struct {
	Checkout string                `json:"checkout"`
	Index    string                `json:"index"`
	Token    string                `json:"token"`
	Holder   osprocess.Incarnation `json:"holder"`
	// Commit is set once the index from before the commit and the one it calls
	// for are both kept beside the record.
	Commit *expectedCommit `json:"commit,omitempty"`
	// Git is the process carrying out that commit; on Linux it names the command
	// supervisor rather than Git itself. Waiting for it is right because the
	// supervisor ends last, after Git and its descendants have settled.
	Git osprocess.Incarnation `json:"git,omitzero"`
}

// expectedCommit tells the commit about to be made from any other.
type expectedCommit struct {
	Branch string `json:"branch"`
	Before string `json:"before"`
	Parent string `json:"parent"`
	Tree   string `json:"tree"`
}

func (c indexClaim) lockPath() string { return c.Index + ".lock" }

// stagedPath is where a file is written before it gets its name in one step.
func (c indexClaim) stagedPath() string { return c.Index + "." + c.Token }

func (l *indexLock) recordPath() string { return filepath.Join(l.records, l.Token+".json") }
func (l *indexLock) oldPath() string    { return filepath.Join(l.records, l.Token+".old") }
func (l *indexLock) newPath() string    { return filepath.Join(l.records, l.Token+".new") }
func (l *indexLock) mergedPath() string { return filepath.Join(l.records, l.Token+".merged") }

func (l *indexLock) step(err error) error {
	if err == nil && l.did != nil {
		l.did()
	}
	return err
}

func (m *gitCommitManager) lockIndex(dir string) (*indexLock, error) {
	if m.lockRecords == "" {
		return nil, errors.New("no place to record a lock on the index")
	}
	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.lockRecords, 0o700); err != nil {
		return nil, err
	}
	lock := &indexLock{records: m.lockRecords, did: m.did, indexClaim: indexClaim{
		Checkout: dir, Index: filepath.Join(repo.GitDir, "index"), Token: rand.Text(),
	}}
	lock.Holder, _ = osprocess.IncarnationOf(os.Getpid())
	if err := lock.record(); err != nil {
		return nil, err
	}
	if err := lock.step(lock.take()); err != nil {
		if locked := (*IndexLockedError)(nil); errors.As(err, &locked) {
			locked.Unfinished = m.unfinishedCommit(lock.lockPath())
		}
		return nil, errors.Join(err, lock.giveBack())
	}
	return lock, nil
}

// unfinishedCommit returns the process ID that a lock of ours still waits for,
// or 0.
func (m *gitCommitManager) unfinishedCommit(lockPath string) int {
	token, err := gitrepo.File(lockPath).Read(gitrepo.MaxRefBytes)
	if err != nil || len(token) == 0 || bytes.ContainsAny(token, "/\\.\x00") {
		return 0
	}
	lock, err := m.readRecord(string(token))
	if err != nil || !lock.Git.Alive() {
		return 0
	}
	return lock.Git.PID
}

func (l *indexLock) record() error {
	raw, err := literaljson.Marshal(l.indexClaim)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: l.records, Rel: filepath.Base(l.recordPath())}, Source: bytes.NewReader(raw), Mode: 0o600, DirMode: 0o700,
	})
	if err != nil {
		return fmt.Errorf("record the lock on the index: %w", err)
	}
	return l.step(nil)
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
		return &IndexLockedError{LockFile: c.lockPath()}
	}
	// A volume without hard links: a process that ends between these two calls
	// leaves an empty lock, which nobody can tell from Git's own.
	file, err := os.OpenFile(c.lockPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return &IndexLockedError{LockFile: c.lockPath()}
	}
	if err != nil {
		return err
	}
	_, err = file.WriteString(c.Token)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(c.lockPath()))
	}
	return nil
}

// expect writes down the commit about to be made of the index at committed, and
// that the checkout's index becomes the one at next.
func (l *indexLock) expect(ctx context.Context, committed, next string, amend bool) error {
	branch, err := ReadBranch(l.Checkout)
	if err != nil {
		return err
	}
	before, err := ResolveOptionalObject(ctx, l.Checkout, "HEAD^{commit}")
	if err != nil {
		return err
	}
	parent := before
	if amend && before != "" {
		if parent, err = ResolveOptionalObject(ctx, l.Checkout, before+"^1"); err != nil {
			return err
		}
	}
	opts := hermeticOpts(0)
	opts.IndexFile = committed
	tree, err := restoreGit(ctx, l.Checkout, opts, "write-tree")
	if err != nil {
		return err
	}
	if err := l.step(copyIndexFile(l.Index, l.oldPath())); err != nil {
		return err
	}
	if err := l.step(copyIndexFile(next, l.newPath())); err != nil {
		return err
	}
	l.Commit = &expectedCommit{Branch: branch, Before: before, Parent: parent, Tree: strings.TrimSpace(string(tree))}
	return l.record()
}

// begun writes down the process that is about to make the commit.
func (l *indexLock) begun(pid int) error {
	process, ok := osprocess.IncarnationOf(pid)
	if !ok {
		return errors.New("the process making the commit cannot be identified")
	}
	l.Git = process
	return l.record()
}

// made reports whether the branch has moved to the expected commit.
func (e expectedCommit) made(ctx context.Context, dir string) (bool, error) {
	branch, err := ReadBranch(dir)
	if err != nil || branch != e.Branch {
		return false, err
	}
	head, err := ResolveOptionalObject(ctx, dir, "HEAD^{commit}")
	if err != nil || head == "" || head == e.Before {
		return false, err
	}
	tree, err := ResolveOptionalObject(ctx, dir, head+"^{tree}")
	if err != nil || tree != e.Tree {
		return false, err
	}
	parent, err := ResolveOptionalObject(ctx, dir, head+"^1")
	return parent == e.Parent, err
}

// settle ends the claim, after the commit as at the next start: a commit that
// was made gets its index, and the lock is given back. When it cannot tell, or
// cannot write the index, everything stays for the next start.
func (l *indexLock) settle(effect gitstate.Effect) error {
	if l.Commit != nil {
		made, err := l.Commit.made(effect, l.Checkout)
		if err != nil {
			return err
		}
		if made {
			if err := l.advance(effect); err != nil {
				return err
			}
		}
	}
	return l.giveBack()
}

// advance brings the checkout's index to what the commit calls for. An entry
// somebody changed since then stays as it is.
func (l *indexLock) advance(effect gitstate.Effect) error {
	held, err := gitrepo.File(l.lockPath()).Read(gitrepo.MaxRefBytes)
	if errors.Is(err, fs.ErrNotExist) {
		// Somebody removed the lock of a process that was gone.
		if err := l.take(); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if string(held) != l.Token {
		return &IndexLockedError{LockFile: l.lockPath()}
	}
	same, err := sameFile(l.Index, l.oldPath())
	if err != nil {
		return err
	}
	if same {
		return l.replaceWith(l.newPath())
	}
	return l.mergeIndex(effect)
}

func (l *indexLock) mergeIndex(effect gitstate.Effect) error {
	if err := copyIndexFile(l.Index, l.mergedPath()); err != nil {
		return err
	}
	var before, called, now operationIndex
	for path, entries := range map[string]*operationIndex{l.oldPath(): &before, l.newPath(): &called, l.mergedPath(): &now} {
		opts := hermeticOpts(0)
		opts.IndexFile = path
		var err error
		if *entries, err = readOperationIndexWithLimit(effect, l.Checkout, opts, 0, math.MaxInt); err != nil {
			return err
		}
	}
	merged := advanceEntries(before, called, now)
	if maps.Equal(merged, now) {
		return nil
	}
	opts := hermeticOpts(0)
	opts.IndexFile = l.mergedPath()
	if err := publishIndexDelta(effect, l.Checkout, opts, now, merged); err != nil {
		return err
	}
	refreshIndex(effect, l.Checkout, opts)
	return l.replaceWith(l.mergedPath())
}

// advanceEntries is now, with the entries of called for every path that still
// has its entries from before.
func advanceEntries(before, called, now operationIndex) operationIndex {
	merged := maps.Clone(now)
	paths := map[string]bool{}
	for _, index := range []operationIndex{before, called} {
		for key := range index {
			paths[key.path] = true
		}
	}
	for path := range paths {
		if !samePathEntries(before, now, path) || samePathEntries(before, called, path) {
			continue
		}
		for stage := 0; stage <= 3; stage++ {
			key := operationIndexKey{path, stage}
			delete(merged, key)
			if entry, ok := called[key]; ok {
				merged[key] = entry
			}
		}
	}
	return merged
}

func samePathEntries(a, b operationIndex, path string) bool {
	for stage := 0; stage <= 3; stage++ {
		key := operationIndexKey{path, stage}
		first, inFirst := a[key]
		second, inSecond := b[key]
		if inFirst != inSecond || first != second {
			return false
		}
	}
	return true
}

// giveBack removes what this claim made — staged files and our lock first, then
// the record and its index copies — and never the lock of anybody else.
func (l *indexLock) giveBack() error {
	for _, path := range []string{l.stagedPath(), l.mergedPath()} {
		if err := l.step(removeIfThere(path)); err != nil {
			return err
		}
	}
	held, err := gitrepo.File(l.lockPath()).Read(gitrepo.MaxRefBytes)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && string(held) == l.Token {
		if err := l.step(removeIfThere(l.lockPath())); err != nil {
			return err
		}
	}
	// Without its two indexes a record still says that nothing is left to do
	// but remove it, so it goes first.
	for _, path := range []string{l.recordPath(), l.oldPath(), l.newPath()} {
		if err := l.step(removeIfThere(path)); err != nil {
			return err
		}
	}
	return nil
}

func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SettleIndexLocks ends the commits this program was making when it was ended
// by force. What a program that still runs holds stays with it. Where only Git
// still runs, the commit is settled once Git ends; the returned channel closes
// after the last one. A repository that cannot be reached or read now keeps its
// record for a later start.
func (m *gitCommitManager) SettleIndexLocks(ctx context.Context) <-chan struct{} {
	settled := make(chan struct{})
	if m.lockRecords == "" {
		close(settled)
		return settled
	}
	var waiting sync.WaitGroup
	entries, err := os.ReadDir(m.lockRecords)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "records of git index locks unread", "err", err)
	}
	recorded := map[string]bool{}
	for _, entry := range entries {
		if token, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
			recorded[token] = true
			lock, err := m.readRecord(token)
			if err == nil && lock.Holder.Ended() {
				if lock.Git.PID != 0 && !lock.Git.Ended() {
					waiting.Go(func() {
						if err := lock.Git.AwaitEnd(ctx); err != nil {
							warnUnsettled(ctx, token, err)
							return
						}
						warnUnsettled(ctx, token, lock.settleLeft(ctx))
					})
					continue
				}
				err = lock.settleLeft(ctx)
			}
			warnUnsettled(ctx, token, err)
		}
	}
	// Indexes whose record is already gone.
	for _, entry := range entries {
		token, kind, _ := strings.Cut(entry.Name(), ".")
		if !recorded[token] && (kind == "old" || kind == "new") {
			_ = removeIfThere(filepath.Join(m.lockRecords, entry.Name()))
		}
	}
	go func() {
		waiting.Wait()
		close(settled)
	}()
	return settled
}

func warnUnsettled(ctx context.Context, token string, err error) {
	if err != nil {
		slog.WarnContext(ctx, "commit cut off by a forced end not settled", "record", token, "err", err)
	}
}

func (m *gitCommitManager) readRecord(token string) (*indexLock, error) {
	lock := &indexLock{records: m.lockRecords, did: m.did}
	lock.Token = token
	raw, err := gitrepo.File(lock.recordPath()).Read(gitrepo.MaxConfigBytes)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &lock.indexClaim); err != nil {
		return nil, err
	}
	if lock.Token != token {
		return nil, errors.New("the record names another lock")
	}
	return lock, nil
}

// settleLeft settles what a program that is gone left.
func (l *indexLock) settleLeft(ctx context.Context) error {
	if _, err := os.Stat(filepath.Dir(l.Index)); err != nil {
		return err
	}
	release, err := gitlease.Repository(ctx, l.Checkout)
	if err != nil {
		return err
	}
	defer release()
	effect, finish, err := gitstate.BeginMutation(ctx, l.Checkout, gitstate.MutationPaths{})
	if err != nil {
		return err
	}
	defer finish()
	return l.settle(effect)
}

// copyIndexFile keeps the time of the index: Git reads the files again that
// are not older than it, and a newer copy would hide an edit made just before.
func copyIndexFile(index, path string) error {
	source, err := gitrepo.File(index).Open()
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

func sameFile(a, b string) (bool, error) {
	first, err := gitrepo.File(a).Read(256 << 20)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return false, err
	}
	second, err := gitrepo.File(b).Read(256 << 20)
	if errors.Is(err, fs.ErrNotExist) {
		return missing, nil
	}
	return !missing && bytes.Equal(first, second), err
}

// replaceWith makes the index at path the checkout's index, with its time.
func (l *indexLock) replaceWith(path string) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(l.Index); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := l.step(copyIndexFile(path, l.stagedPath())); err != nil {
		return err
	}
	if err := os.Chmod(l.stagedPath(), mode); err != nil {
		return err
	}
	return l.step(os.Rename(l.stagedPath(), l.Index))
}
