package sourcecatalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pagedview"
)

const structuralFormat = "structural-tree-v3"
const structuralFileSuffix = ".tree"

// A checkpoint restores directory by directory, so one a few minutes old costs
// only the directories that changed since. Writing one is a whole-tree copy.
const structuralCheckpointInterval = 5 * time.Minute

// checkpointRecord binds a published structural checkpoint's fingerprint to
// the exact file identity and modification time verified at publication.
type checkpointRecord struct {
	valid       bool
	fingerprint pagedview.Fingerprint
	info        os.FileInfo
	recorded    time.Time
}

// Checkpoint scheduling owns its admission and cancellation independently of publication.
type structuralCheckpoint struct {
	mu         sync.Mutex
	cancel     context.CancelFunc
	done       chan struct{}
	pending    bool
	urgent     chan struct{}
	drained    bool
	lastError  error
	nextWrite  time.Time
	record     checkpointRecord
	afterWrite func()
}

func (s *structuralCheckpoint) Schedule(parent context.Context, write func(context.Context) (bool, error)) {
	s.schedule(parent, write, false)
}

func (s *structuralCheckpoint) schedule(parent context.Context, write func(context.Context) (bool, error), immediate bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained {
		return
	}
	s.pending = true
	if s.urgent == nil {
		s.urgent = make(chan struct{}, 1)
	}
	if immediate && s.done != nil {
		select {
		case s.urgent <- struct{}{}:
		default:
		}
	}
	if immediate {
		s.nextWrite = time.Time{}
	}
	if s.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	s.cancel = cancel
	s.done = make(chan struct{})
	go s.run(ctx, write)
}

func (s *structuralCheckpoint) run(ctx context.Context, write func(context.Context) (bool, error)) {
	for {
		s.mu.Lock()
		if ctx.Err() != nil || !s.pending {
			s.finishLocked()
			s.mu.Unlock()
			return
		}
		next := s.nextWrite
		s.mu.Unlock()
		timer := time.NewTimer(max(0, time.Until(next)))
		select {
		case <-ctx.Done():
			timer.Stop()
			s.mu.Lock()
			s.finishLocked()
			s.mu.Unlock()
			return
		case <-timer.C:
		case <-s.urgent:
			timer.Stop()
		}
		s.mu.Lock()
		s.pending = false
		s.mu.Unlock()
		written, err := write(ctx)
		s.mu.Lock()
		s.lastError = err
		if written {
			s.nextWrite = time.Now().Add(structuralCheckpointInterval)
		}
		s.mu.Unlock()
	}
}

func (s *structuralCheckpoint) finishLocked() {
	s.cancel()
	close(s.done)
	s.done, s.cancel = nil, nil
}

// checkpointStructure writes the head when it is complete. An incomplete head
// could never restore, so it is skipped and the next complete publication
// schedules the write again.
func (s *indexStore) checkpointStructure(ctx context.Context) (bool, error) {
	release, err := s.stores.broker.Acquire(ctx, backgroundwork.Request{
		Key: s.workKey() + ":checkpoint", Lane: s.root.Path,
		Priority: backgroundwork.PriorityProactive, Resources: []backgroundwork.Resource{backgroundwork.ResourceIO},
	})
	if err != nil {
		return false, err
	}
	defer release()
	pin, err := s.retainGeneration(0, true)
	if err != nil {
		return false, err
	}
	defer func() { pin.Release() }()
	replacement, err := s.compactCheckpointPin(ctx, pin)
	if err != nil {
		return false, err
	}
	if replacement != nil {
		pin.Release()
		pin = replacement
	}
	if !pin.value.complete {
		return false, nil
	}
	fingerprint, err := structuralCheckpointFingerprint(ctx, pin.value)
	if err != nil {
		return false, err
	}
	s.checkpoint.mu.Lock()
	unchanged := s.checkpoint.record.valid && s.checkpoint.record.fingerprint == fingerprint
	s.checkpoint.mu.Unlock()
	if unchanged {
		return false, nil
	}

	// Clear any prior record before replacing the file so no reader can observe
	// the new file's timestamp paired with the previous head's fingerprint.
	s.checkpoint.mu.Lock()
	s.checkpoint.record = checkpointRecord{}
	s.checkpoint.mu.Unlock()

	started := time.Now()
	record, err := s.writePinnedCheckpoint(ctx, pin)
	if err != nil {
		return false, err
	}
	s.checkpoint.mu.Lock()
	afterWrite := s.checkpoint.afterWrite
	s.checkpoint.mu.Unlock()
	if afterWrite != nil {
		afterWrite()
	}
	if record.valid {
		record.fingerprint = fingerprint
		s.checkpoint.mu.Lock()
		s.checkpoint.record = record
		s.checkpoint.mu.Unlock()
	}
	slog.DebugContext(ctx, "Structural checkpoint written", "root", s.root.ID, "generation", pin.Generation,
		"directories", pin.value.directories.Len(), "write_ms", time.Since(started).Milliseconds())
	return true, nil
}

func (s *indexStore) writePinnedCheckpoint(ctx context.Context, pin *GenerationPin) (checkpointRecord, error) {
	reader, writer := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		err := writeStructuralCheckpoint(ctx, writer, s.root, pin.value)
		_ = writer.CloseWithError(err)
		finished <- err
	}()
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: filepath.Dir(s.structureFile), Rel: filepath.Base(s.structureFile)},
		Source:   reader, Mode: 0o600, DirMode: 0o700,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error { return ctx.Err() },
	})
	_ = reader.CloseWithError(err)
	writeErr := <-finished
	if err != nil {
		return checkpointRecord{}, err
	}
	if writeErr != nil {
		return checkpointRecord{}, writeErr
	}
	return verifyPublishedCheckpoint(s.structureFile, res), nil
}

func verifyPublishedCheckpoint(file string, res fseffect.Result) checkpointRecord {
	f, err := os.Open(file)
	if err != nil {
		return checkpointRecord{}
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != res.Bytes {
		return checkpointRecord{}
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return checkpointRecord{}
	}
	if hex.EncodeToString(hasher.Sum(nil)) != res.SHA256 {
		return checkpointRecord{}
	}
	return checkpointRecord{
		valid:    true,
		info:     info,
		recorded: info.ModTime(),
	}
}

func (s *structuralCheckpoint) Drain() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drained = true
	s.pending = false
	if s.cancel != nil {
		s.cancel()
	}
	return s.done
}

func (s *structuralCheckpoint) Drained() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drained
}

func (s *structuralCheckpoint) Status() (<-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done, s.lastError
}

func (s *structuralCheckpoint) Active() bool {
	done, _ := s.Status()
	return done != nil
}

// recordedAt returns the conservative modification time bound to the published
// checkpoint file holding head's content, or false if the file is missing,
// replaced, modified, or does not match the published record.
func (s *structuralCheckpoint) recordedAt(ctx context.Context, file string, head *structuralGeneration) (time.Time, bool) {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return time.Time{}, false
	}
	fingerprint, err := structuralCheckpointFingerprint(ctx, head)
	if err != nil {
		return time.Time{}, false
	}
	s.mu.Lock()
	rec := s.record
	s.mu.Unlock()
	if !rec.valid || rec.fingerprint != fingerprint || rec.info == nil {
		return time.Time{}, false
	}
	if !os.SameFile(info, rec.info) || info.Size() != rec.info.Size() || !info.ModTime().Equal(rec.recorded) {
		return time.Time{}, false
	}
	return rec.recorded, true
}

// The recursive range fingerprint excludes generation and observation clocks.
func structuralCheckpointFingerprint(ctx context.Context, generation *structuralGeneration) (pagedview.Fingerprint, error) {
	root, _, err := generation.directories.Get(ctx, ".")
	if err != nil {
		return pagedview.Fingerprint{}, err
	}
	index := pagedview.RangeIndex[TreeItem]{Store: generation, Root: root.page}
	return DirectoryBodyFingerprint(ctx, &index, ".", stateOf(root.observation), true)
}
