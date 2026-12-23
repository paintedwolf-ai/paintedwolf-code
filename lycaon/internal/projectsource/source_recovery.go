package projectsource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

type sourceRecovery struct {
	db              db.Handle
	objects         RecoveryStorage
	stateMu         sync.Mutex
	lifecycle       sync.RWMutex
	quota           func() int64
	recoveryBytes   map[string][]byte
	recoveryEntries map[string][]sourceledger.RecoveryEntry
	reclaim         *recoveryReclaimer
}

type recoveryReclaimer struct {
	mu      sync.Mutex
	cond    *sync.Cond
	cancel  context.CancelFunc
	reqSeq  uint64
	doneSeq uint64
	running bool
	closed  bool
	fgCount int
}

var ErrSourceRecoveryQuota = errors.New("source recovery content exceeds the history byte quota")

var ErrSourceRecoveryFailed = errors.New("could not preserve file recovery data")

// captureRecovery keeps exact entries, including ignored files and empty folders.
// Unsupported special files stop the operation before any entry moves.
func (s *sourceRecovery) captureRecovery(ctx context.Context, plan *sourceMutationPlan, abs string, memory sourceeffect.Memory) error {
	rel, err := sourceRelativePath(plan.RootPath, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return ErrSourcePathDenied
	}
	scope, base, err := recoveryScope(plan.RootPath, rel)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSourceRecoveryFailed, err)
	}
	defer func() { _ = scope.Close() }()
	retained, err := s.beginRecoveryCapture(ctx, plan, api.SourceOperationPhasePreserving)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSourceRecoveryFailed, err)
	}
	defer retained.close()

	capture := func(current string, info fs.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(base, filepath.FromSlash(current))
		if err != nil {
			return err
		}
		saved := sourceledger.RecoveryEntry{Path: filepath.ToSlash(rel), Mode: uint32(info.Mode())}
		switch {
		case info.Mode().IsRegular():
		case info.Mode()&os.ModeSymlink != 0:
			saved.Link, err = scope.Readlink(current)
		case info.IsDir():
		default:
			err = fmt.Errorf("cannot preserve special file %s", rel)
		}
		if err != nil {
			return err
		}
		_, err = retained.append(ctx, saved, scope, current, nil)
		if err != nil {
			return err
		}
		return nil
	}
	if base == "." {
		err = walkSourceTree(ctx, scope, ".", memory, capture)
	} else {
		info, statErr := scope.Lstat(base)
		if statErr != nil {
			return statErr
		}
		err = capture(base, info)
	}

	if err == nil {
		err = retained.finish(ctx)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSourceRecoveryFailed, err)
	}
	return nil
}

func (s *sourceRecovery) copyRecoveryFile(ctx context.Context, sha string, dst io.Writer) error {
	if s.objects != nil {
		return s.objects.CopyRecoveryFile(ctx, sha, dst)
	}
	s.stateMu.Lock()
	content, ok := s.recoveryBytes[sha]
	s.stateMu.Unlock()
	if !ok {
		return fmt.Errorf("retained content unavailable")
	}
	_, err := dst.Write(content)
	return err
}

func (s *SourceEffects) applySourceRestore(ctx context.Context, row *sourceMutationRow) error {
	if row.Plan.NativeTrash != nil {
		return s.restoreNativeTrash(ctx, row)
	}
	plan := &row.Plan
	if sourceMutationPathExists(plan.AbsPath) {
		if !plan.EffectStarted {
			return ErrSourceExists
		}
		if err := requireSourceIdentity(plan.AbsPath, plan.DestinationIdentity); err != nil {
			return err
		}
		return requireSourceFingerprint(ctx, plan.AbsPath, plan.TreeSHA, row.memory)
	}
	if plan.RecoveryCount == 0 {
		return ErrSourceRecoveryFailed
	}
	stageScope, err := s.openSourceStage(ctx, row, plan.AbsPath)
	if err != nil {
		return err
	}
	defer func() { _ = stageScope.Close() }()
	target := filepath.Join(plan.StageAbs, "entry")
	if err := s.recovery.restoreRecoveryManifest(ctx, plan, stageScope, "entry"); err != nil {
		return fmt.Errorf("%w: %w", ErrSourceRecoveryFailed, err)
	}
	reportSourceProgress(ctx, api.SourceOperationPhaseVerifying, plan.RecoveryCount, 0)
	if err := requireSourceFingerprint(ctx, target, plan.TreeSHA, row.memory); err != nil {
		return err
	}
	plan.DestinationIdentity, err = fspath.EntryIdentity(target)
	if err != nil {
		return err
	}
	err = s.publishSourceStage(ctx, row, plan.Path)
	if os.IsExist(err) {
		return ErrSourceMutationDiverged
	}
	if err != nil {
		return err
	}
	return s.removeSourceStage(plan)
}

func (s *sourceRecovery) walkRecovery(ctx context.Context, plan *sourceMutationPlan, reverse bool, visit func(sourceledger.RecoveryEntry) error) error {
	if s.objects != nil {
		return s.objects.WalkRecovery(ctx, plan.ProjectID, plan.RecoveryID, plan.RecoveryCount, reverse, visit)
	}
	s.stateMu.Lock()
	entries := s.recoveryEntries[plan.RecoveryID]
	s.stateMu.Unlock()
	if int64(len(entries)) != plan.RecoveryCount {
		return ErrSourceRecoveryFailed
	}
	for i := range entries {
		index := i
		if reverse {
			index = len(entries) - 1 - i
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(entries[index]); err != nil {
			return err
		}
	}
	return nil
}

func (s *sourceRecovery) restoreRecoveryManifest(ctx context.Context, plan *sourceMutationPlan, scope *os.Root, base string) error {
	progress := newSourceWorkProgress(ctx, api.SourceOperationPhaseRestoring)
	if err := s.walkRecovery(ctx, plan, false, func(entry sourceledger.RecoveryEntry) error {
		if err := s.restoreRecoveryEntry(ctx, entry, scope, base, progress); err != nil {
			return err
		}
		progress.entry()
		return nil
	}); err != nil {
		return err
	}
	progress.report(true)
	return s.walkRecovery(ctx, plan, true, func(entry sourceledger.RecoveryEntry) error { return restoreRecoveryMode(entry, scope, base) })
}

func (s *sourceRecovery) restoreRecoveryEntry(ctx context.Context, entry sourceledger.RecoveryEntry, scope *os.Root, base string, progress *sourceWorkProgress) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Path != "." && !filepath.IsLocal(filepath.FromSlash(entry.Path)) {
		return ErrSourcePathDenied
	}
	path := filepath.Join(base, filepath.FromSlash(entry.Path))
	mode := os.FileMode(entry.Mode)
	switch {
	case mode.IsDir():
		return scope.Mkdir(path, 0o700)
	case mode&os.ModeSymlink != 0:
		return scope.Symlink(entry.Link, path)
	case mode.IsRegular():
		return s.restoreRecoveryFile(ctx, scope, path, mode, entry.SHA, progress)
	default:
		return ErrSourceRecoveryFailed
	}
}

func restoreRecoveryMode(entry sourceledger.RecoveryEntry, scope *os.Root, base string) error {
	if entry.Path != "." && !filepath.IsLocal(filepath.FromSlash(entry.Path)) {
		return ErrSourcePathDenied
	}
	if os.FileMode(entry.Mode).IsDir() {
		dir, err := scope.Open(filepath.Join(base, filepath.FromSlash(entry.Path)))
		if err != nil {
			return err
		}
		syncErr := dir.Chmod(os.FileMode(entry.Mode))
		if syncErr == nil {
			syncErr = fseffect.SyncDirectory(scope, filepath.Join(base, filepath.FromSlash(entry.Path)))
		}
		return errors.Join(syncErr, dir.Close())
	}
	return nil
}

func (s *sourceRecovery) restoreRecoveryFile(ctx context.Context, scope *os.Root, path string, mode os.FileMode, sha string, progress *sourceWorkProgress) error {
	f, err := scope.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	copyErr := s.copyRecoveryFile(ctx, sha, io.MultiWriter(f, progress))
	if copyErr == nil {
		copyErr = f.Chmod(mode)
	}
	if copyErr == nil {
		copyErr = fssync.File(f)
	}
	return errors.Join(copyErr, f.Close())
}

// Traversal holds the selected directory and preserves symbolic links.
func recoveryScope(rootPath, path string) (*os.Root, string, error) {
	scope, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, "", err
	}
	base := filepath.FromSlash(path)
	info, err := scope.Lstat(base)
	if err != nil {
		_ = scope.Close()
		return nil, "", err
	}
	if !info.IsDir() {
		return scope, base, nil
	}
	selected, err := scope.OpenRoot(base)
	_ = scope.Close()
	if err != nil {
		return nil, "", err
	}
	opened, err := selected.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = selected.Close()
		if err != nil {
			return nil, "", err
		}
		return nil, "", ErrSourceMutationDiverged
	}
	return selected, ".", nil
}

// A capture owns the manifest and the exact bytes its fingerprint names.
type sourceRecoveryCapture struct {
	service  *sourceRecovery
	plan     *sourceMutationPlan
	writer   *sourceledger.RecoveryWriter
	digest   *sourceTreeDigest
	progress *sourceWorkProgress
	root     sourceHistoryBuffer
	rootSHA  string
	quota    int64
}

func (s *sourceRecovery) beginRecoveryCapture(ctx context.Context, plan *sourceMutationPlan, phase api.SourceOperationPhase) (*sourceRecoveryCapture, error) {
	capture := &sourceRecoveryCapture{service: s, plan: plan, quota: s.quota(), digest: newSourceTreeDigest(), progress: newSourceWorkProgress(ctx, phase)}
	if s.objects != nil {
		writer, err := s.objects.BeginRecovery(ctx, plan.ProjectID, plan.RecoveryID)
		if err != nil {
			return nil, err
		}
		capture.writer = writer
	} else {
		if s.db != nil {
			return nil, ErrSourceRecoveryFailed
		}
		s.stateMu.Lock()
		s.recoveryEntries[plan.RecoveryID] = nil
		s.stateMu.Unlock()
	}
	return capture, nil
}

func (c *sourceRecoveryCapture) close() {
	if c.writer != nil {
		c.writer.Close()
	}
}

func (c *sourceRecoveryCapture) append(ctx context.Context, entry sourceledger.RecoveryEntry, root *os.Root, path string, destination io.Writer) (sourceledger.RecoveryEntry, error) {
	writers := []io.Writer{c}
	if destination != nil {
		writers = append(writers, destination)
	}
	if entry.Path == "." {
		writers = append(writers, &c.root)
	}
	sink := io.MultiWriter(writers...)
	var err error
	if c.writer != nil {
		entry, err = c.writer.Append(ctx, entry, root, path, sink)
	} else {
		entry, err = c.appendMemory(entry, root, path, sink)
	}
	if err != nil {
		return entry, err
	}
	if err := c.digest.append(entry); err != nil {
		return entry, err
	}
	if entry.Path == "." {
		c.rootSHA = entry.SHA
		if os.FileMode(entry.Mode)&os.ModeSymlink != 0 {
			_, _ = c.root.Write([]byte(entry.Link))
			c.rootSHA = sourceblob.ContentSHA([]byte(entry.Link))
		}
	}
	c.progress.entry()
	return entry, nil
}

// Write admits bytes before either capture storage or a copied destination.
func (c *sourceRecoveryCapture) Write(p []byte) (int, error) {
	if int64(len(p)) > c.quota-c.progress.bytes {
		return 0, ErrSourceRecoveryQuota
	}
	return c.progress.Write(p)
}

func (c *sourceRecoveryCapture) appendMemory(entry sourceledger.RecoveryEntry, root *os.Root, path string, destination io.Writer) (sourceledger.RecoveryEntry, error) {
	if os.FileMode(entry.Mode).IsRegular() {
		file, err := root.Open(path)
		if err != nil {
			return entry, err
		}
		defer func() { _ = file.Close() }()
		before, err := file.Stat()
		if err != nil {
			return entry, err
		}
		remaining := c.quota - c.progress.bytes
		if before.Size() > remaining {
			return entry, ErrSourceRecoveryQuota
		}
		if before.Mode() != os.FileMode(entry.Mode) {
			return entry, ErrSourceMutationDiverged
		}
		var body bytes.Buffer
		n, err := io.Copy(io.MultiWriter(destination, &body), contextio.Reader{Context: c.progress.ctx, Source: io.LimitReader(file, remaining+1)})
		if err != nil {
			return entry, err
		}
		after, err := file.Stat()
		if err != nil {
			return entry, err
		}
		if n != before.Size() || !sameSourceFileVersion(before, after) {
			return entry, ErrSourceMutationDiverged
		}
		content := body.Bytes()
		entry.SHA = sourceblob.ContentSHA(content)
		c.service.stateMu.Lock()
		c.service.recoveryBytes[entry.SHA] = content
		c.service.stateMu.Unlock()
	}
	c.service.stateMu.Lock()
	c.service.recoveryEntries[c.plan.RecoveryID] = append(c.service.recoveryEntries[c.plan.RecoveryID], entry)
	c.service.stateMu.Unlock()
	return entry, nil
}

func (c *sourceRecoveryCapture) finish(ctx context.Context) error {
	plan := c.plan
	sha := c.digest.sum()
	if plan.TreeSHA != "" && plan.TreeSHA != sha {
		return ErrSourceMutationDiverged
	}
	expected := plan.AfterSHA
	if plan.Kind == "delete" {
		expected = plan.BaseSHA256
	}
	if expected != "" && expected != c.rootSHA {
		return ErrSourceMutationDiverged
	}
	if c.writer != nil {
		if err := c.writer.Flush(ctx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.progress.entries == 0 {
		return fmt.Errorf("%w: empty manifest", ErrSourceRecoveryFailed)
	}
	plan.TreeSHA, plan.RecoveryCount = sha, c.progress.entries
	if c.rootSHA != "" {
		if plan.Kind == "delete" {
			plan.Before, plan.BaseSHA256, plan.BeforeSize = c.root.body, c.rootSHA, c.root.size
		} else {
			plan.After, plan.AfterSHA, plan.AfterSize = c.root.body, c.rootSHA, c.root.size
		}
	} else if plan.Kind == "delete" {
		plan.BeforeSize = c.progress.bytes
	} else {
		plan.AfterSize = c.progress.bytes
	}
	c.progress.report(true)
	return nil
}
