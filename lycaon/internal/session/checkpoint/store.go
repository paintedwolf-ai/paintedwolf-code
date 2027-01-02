package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// Checkpoints retain pre-turn state for rewind coverage checks.
const (
	ManifestVersion          = 1
	checkpointAnchorsDirName = "anchors"

	checkpointDirPerm os.FileMode = 0o750

	MaxPaths = 500
)

// PathOp distinguishes captured content from an absent path.
type PathOp string

const (
	// OpSnapshot references captured file content.
	OpSnapshot PathOp = "snapshot"
	// OpAbsent records a path that did not exist before the turn.
	OpAbsent PathOp = "absent"
)

// PathEntry is one path's pre-turn state.
type PathEntry struct {
	Op     PathOp `json:"op"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	// RootID is the attached project root the path was recorded against.
	// Empty on legacy manifests and session-artifact paths.
	RootID string `json:"root_id,omitempty"`
	// Path is the root-relative path when the manifest key is root-scoped.
	Path string `json:"path,omitempty"`
}

func entryKey(rootID, rel string) string {
	rootID = strings.TrimSpace(rootID)
	rel = NormalizePath(rel)
	if rel == "" {
		return ""
	}
	if rootID == "" {
		return rel
	}
	return rootID + "\x00" + rel
}

func parseEntryKey(key, entryRoot, entryPath string) (rootID, rel string) {
	rootID = strings.TrimSpace(entryRoot)
	rel = strings.TrimSpace(entryPath)
	if idx := strings.IndexByte(key, 0); idx >= 0 {
		if rootID == "" {
			rootID = strings.TrimSpace(key[:idx])
		}
		if rel == "" {
			rel = key[idx+1:]
		}
		return rootID, rel
	}
	if rel == "" {
		rel = key
	}
	return rootID, rel
}

// Manifest is the sealed pre-turn state for one prompt anchor.
type Manifest struct {
	Version         int                  `json:"version"`
	SessionID       string               `json:"session_id"`
	AnchorMessageID string               `json:"anchor_message_id"`
	SealedAt        time.Time            `json:"sealed_at"`
	ProjectDir      string               `json:"project_dir"`
	Paths           map[string]PathEntry `json:"paths"`
	// Skipped lists paths that could not be captured.
	Skipped []string `json:"skipped,omitempty"`
	// Truncated marks a manifest that exceeded the path cap.
	Truncated bool `json:"truncated,omitempty"`
	// BlueprintPath detects binding changes during the selected turns.
	BlueprintPath string `json:"blueprint_path,omitempty"`
}

// References publishes, reads and drops checkpoint manifests and their
// content references.
type References interface {
	PutCheckpoint(ctx context.Context, root, priorRoot, session, anchor, sealed, manifest string, objects []checkpointrefs.Object) error
	ReadCheckpoint(ctx context.Context, root, session, anchor string) (string, error)
	ReadCheckpointForRewind(ctx context.Context, session, anchor string) (string, error)
	DropCheckpoint(ctx context.Context, session, anchor string) error
}

// Store keeps pre-images outside the project tree.
type Store struct {
	stateRoot         string
	root              string
	projectDir        string
	references        References
	objects           *sourceblob.Store
	pendingObject     checkpointrefs.Object
	maxCaptureBytes   int64
	beforeCaptureOpen func()
	beforeCaptureRead func()
}

// New binds checkpoints to project and engine state roots.
func New(stateRoot, projectDir string, references References) *Store {
	stateRoot = strings.TrimSpace(stateRoot)
	projectDir = strings.TrimSpace(projectDir)
	if stateRoot == "" || projectDir == "" || references == nil {
		return nil
	}
	projectDir = filepath.Clean(projectDir)
	return &Store{
		stateRoot:  stateRoot,
		root:       enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(stateRoot), projectDir),
		projectDir: projectDir,
		references: references,
		objects:    sourceblob.New(filepath.Join(stateRoot, enginepaths.SourceContentDirName)),
	}
}

// anchorsRoot holds checkpoint directory markers for session cleanup.
func (s *Store) anchorsRoot() string {
	return filepath.Join(s.root, checkpointAnchorsDirName)
}

// safeIDSegment accepts one plain path segment.
func safeIDSegment(id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." {
		return "", false
	}
	if strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, ".") {
		return "", false
	}
	if filepath.Base(id) != id || filepath.IsAbs(id) {
		return "", false
	}
	return id, true
}

func (s *Store) sessionDir(sessionID string) (string, bool) {
	id, ok := safeIDSegment(sessionID)
	if !ok {
		return "", false
	}
	return filepath.Join(s.anchorsRoot(), id), true
}

func (s *Store) anchorDir(sessionID, anchorMessageID string) (string, bool) {
	sessDir, ok := s.sessionDir(sessionID)
	if !ok {
		return "", false
	}
	anchor, ok := safeIDSegment(anchorMessageID)
	if !ok {
		return "", false
	}
	return filepath.Join(sessDir, anchor), true
}

// skipCheckpointPath rejects paths outside the project tree.
func skipCheckpointPath(rel string) bool {
	rel = filepath.ToSlash(rel)
	if rel == "" || rel == "." {
		return true
	}
	return strings.HasPrefix(rel, "../") || rel == ".." || filepath.IsAbs(rel)
}

// Open starts a copy-on-write checkpoint for one prompt, or resumes an existing
// checkpoint for the same session and anchor without overwriting it.
func (s *Store) Open(ctx context.Context, sessionID, anchorMessageID string) (*Manifest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("checkpoint store not configured")
	}
	dir, ok := s.anchorDir(sessionID, anchorMessageID)
	if !ok {
		return nil, fmt.Errorf("checkpoint open requires plain session and anchor ids")
	}
	sessionID = strings.TrimSpace(sessionID)
	anchorMessageID = strings.TrimSpace(anchorMessageID)
	if existing, err := s.Load(ctx, sessionID, anchorMessageID); err == nil && existing != nil {
		if existing.Paths == nil {
			existing.Paths = make(map[string]PathEntry)
		}
		if err := os.MkdirAll(dir, checkpointDirPerm); err != nil {
			return nil, err
		}
		return existing, nil
	} else if err != nil && !errors.Is(err, checkpointrefs.ErrMissing) {
		return nil, err
	}
	man := &Manifest{
		Version:         ManifestVersion,
		SessionID:       sessionID,
		AnchorMessageID: anchorMessageID,
		SealedAt:        time.Now().UTC(),
		ProjectDir:      s.projectDir,
		Paths:           make(map[string]PathEntry),
	}
	if err := os.MkdirAll(dir, checkpointDirPerm); err != nil {
		return nil, err
	}
	if err := s.write(ctx, man); err != nil {
		return nil, err
	}
	return man, nil
}

// CapturePreImage records the first pre-turn state for a path in the store's primary directory.
func (s *Store) CapturePreImage(ctx context.Context, sessionID, anchorMessageID, rel, rootID string) error {
	return s.CapturePreImageInDir(ctx, sessionID, anchorMessageID, rel, rootID, "")
}

// CapturePreImageInDir records the first pre-turn state for a path in sourceDir
// (defaulting to the store's primary project directory when empty).
func (s *Store) CapturePreImageInDir(ctx context.Context, sessionID, anchorMessageID, rel, rootID, sourceDir string) error {
	if s == nil {
		return nil
	}
	release := s.objects.AcquireReferenceLease()
	defer release()
	rel = NormalizePath(rel)
	if rel == "" || skipCheckpointPath(rel) {
		return nil
	}
	rootID = strings.TrimSpace(rootID)
	key := entryKey(rootID, rel)
	man, err := s.Load(ctx, sessionID, anchorMessageID)
	if err != nil {
		return err
	}
	if man.Truncated {
		return nil
	}
	if _, done := man.Paths[key]; done {
		return nil
	}
	for _, skipped := range man.Skipped {
		if skipped == key {
			return nil
		}
	}
	if len(man.Paths) >= MaxPaths {
		man.Truncated = true
		return s.write(ctx, man)
	}
	captureDir := strings.TrimSpace(sourceDir)
	if captureDir == "" {
		captureDir = s.projectDir
	}
	entry, skip, err := s.capturePathInDir(ctx, captureDir, rel)
	if err != nil {
		return err
	}
	entry.RootID = rootID
	if rootID != "" {
		entry.Path = rel
	}
	if skip {
		man.Skipped = append(man.Skipped, key)
		sort.Strings(man.Skipped)
	} else {
		man.Paths[key] = entry
	}
	return s.write(ctx, man)
}

// CaptureBlueprintBinding records the pre-turn bound path once per anchor.
func (s *Store) CaptureBlueprintBinding(ctx context.Context, sessionID, anchorMessageID, path string) error {
	if s == nil {
		return nil
	}
	path = NormalizePath(path)
	if path == "" {
		return nil
	}
	man, err := s.Load(ctx, sessionID, anchorMessageID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(man.BlueprintPath) != "" {
		return nil
	}
	man.BlueprintPath = path
	return s.write(ctx, man)
}

const truncatedMarkerFile = "truncated"

func (s *Store) truncatedMarkerPath(sessionID, anchorMessageID string) (string, bool) {
	dir, ok := s.anchorDir(sessionID, anchorMessageID)
	if !ok {
		return "", false
	}
	return filepath.Join(dir, truncatedMarkerFile), true
}

func (s *Store) persistTruncatedMarker(sessionID, anchorMessageID string) {
	if s == nil {
		return
	}
	path, ok := s.truncatedMarkerPath(sessionID, anchorMessageID)
	if !ok {
		return
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   strings.NewReader("1\n"),
		Mode:     0o600,
		DirMode:  checkpointDirPerm,
	}); err != nil {
		slog.Warn("write checkpoint truncated marker", "session_id", sessionID, "anchor_message_id", anchorMessageID, "err", err)
	}
}

func truncatedMarkerPathAt(stateRoot, projectDir, sessionID, anchorMessageID string) (string, bool) {
	if strings.TrimSpace(stateRoot) == "" || strings.TrimSpace(projectDir) == "" {
		return "", false
	}
	sess, ok := safeIDSegment(sessionID)
	if !ok {
		return "", false
	}
	anchor, ok := safeIDSegment(anchorMessageID)
	if !ok {
		return "", false
	}
	root := enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(stateRoot), projectDir)
	return filepath.Join(root, checkpointAnchorsDirName, sess, anchor, truncatedMarkerFile), true
}

func hasTruncatedMarkerAt(stateRoot, projectDir, sessionID, anchorMessageID string) bool {
	path, ok := truncatedMarkerPathAt(stateRoot, projectDir, sessionID, anchorMessageID)
	if !ok {
		return false
	}
	_, err := os.Stat(path)
	if err == nil {
		return true
	}
	return !os.IsNotExist(err)
}

// decodeManifestWithTruncatedMarker reads a manifest and its incomplete marker.
// The marker is kept under the path of the store that wrote it: the manifest's
// own, or one of projectDirs when the project has since named the folder otherwise.
func decodeManifestWithTruncatedMarker(raw, stateRoot string, projectDirs []string, sessionID, anchorMessageID string) (*Manifest, error) {
	var man Manifest
	if err := json.Unmarshal([]byte(raw), &man); err != nil {
		return nil, err
	}
	if man.Version != ManifestVersion {
		return nil, fmt.Errorf("checkpoint manifest version %d unsupported", man.Version)
	}
	marked := func(projectDir string) bool {
		return hasTruncatedMarkerAt(stateRoot, projectDir, sessionID, anchorMessageID)
	}
	man.Truncated = man.Truncated || marked(man.ProjectDir) || slices.ContainsFunc(projectDirs, marked)
	return &man, nil
}

func (s *Store) hasTruncatedMarker(sessionID, anchorMessageID string) bool {
	if s == nil {
		return false
	}
	return hasTruncatedMarkerAt(s.stateRoot, s.projectDir, sessionID, anchorMessageID)
}

func (s *Store) clearTruncatedMarker(sessionID, anchorMessageID string) {
	if s == nil {
		return
	}
	path, ok := s.truncatedMarkerPath(sessionID, anchorMessageID)
	if !ok {
		return
	}
	_ = os.Remove(path)
}

// MarkTruncated records incomplete path coverage.
func (s *Store) MarkTruncated(ctx context.Context, sessionID, anchorMessageID string) error {
	if s == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		s.persistTruncatedMarker(sessionID, anchorMessageID)
		return err
	}
	man, err := s.Load(ctx, sessionID, anchorMessageID)
	if err != nil {
		if !errors.Is(err, checkpointrefs.ErrMissing) {
			s.persistTruncatedMarker(sessionID, anchorMessageID)
		}
		return err
	}
	if man.Truncated && !s.hasTruncatedMarker(sessionID, anchorMessageID) {
		return nil
	}
	man.Truncated = true
	if err := s.write(ctx, man); err != nil {
		s.persistTruncatedMarker(sessionID, anchorMessageID)
		return err
	}
	s.clearTruncatedMarker(sessionID, anchorMessageID)
	return nil
}

func (s *Store) write(ctx context.Context, man *Manifest) error {
	raw, err := json.Marshal(man)
	if err != nil {
		return err
	}
	objects := make([]checkpointrefs.Object, 0, len(man.Paths))
	for path, entry := range man.Paths {
		if entry.Op != OpSnapshot {
			continue
		}
		object := checkpointrefs.Object{Path: path, SHA256: entry.SHA256, Size: entry.Size, Mode: int64(entry.Mode)}
		if s.pendingObject.SHA256 == entry.SHA256 {
			object.Rel = s.pendingObject.Rel
			object.StoredSize = s.pendingObject.StoredSize
			object.GitSHA1 = s.pendingObject.GitSHA1
			object.GitSHA256 = s.pendingObject.GitSHA256
		}
		objects = append(objects, object)
	}
	saved, prior := s.rootKeys()
	return s.references.PutCheckpoint(ctx, saved, prior, man.SessionID, man.AnchorMessageID, man.SealedAt.UTC().Format(time.RFC3339Nano), string(raw), objects)
}

func (s *Store) captureLimit() int64 {
	if s != nil && s.maxCaptureBytes > 0 {
		return s.maxCaptureBytes
	}
	return sourceblob.MaxRevisionContentBytes
}

// capturePathInDir snapshots readable regular files within the byte cap from rootDir.
func (s *Store) capturePathInDir(ctx context.Context, rootDir, rel string) (entry PathEntry, skip bool, err error) {
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if cleanRel == "." || !filepath.IsLocal(cleanRel) {
		return PathEntry{}, true, nil
	}
	root, openRootErr := os.OpenRoot(rootDir)
	if errors.Is(openRootErr, os.ErrNotExist) {
		return PathEntry{Op: OpAbsent}, false, nil
	}
	if openRootErr != nil {
		return PathEntry{}, true, nil
	}
	defer func() { _ = root.Close() }()

	linfo, statErr := root.Lstat(cleanRel)
	if errors.Is(statErr, os.ErrNotExist) {
		return PathEntry{Op: OpAbsent}, false, nil
	}
	if statErr != nil {
		return PathEntry{}, true, nil
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return PathEntry{}, true, nil
	}
	limit := s.captureLimit()
	if linfo.Size() < 0 || linfo.Size() > limit {
		return PathEntry{}, true, nil
	}
	if s.beforeCaptureOpen != nil {
		s.beforeCaptureOpen()
	}
	f, openErr := root.Open(cleanRel)
	if errors.Is(openErr, os.ErrNotExist) {
		return PathEntry{Op: OpAbsent}, false, nil
	}
	if openErr != nil {
		return PathEntry{}, true, nil
	}
	defer func() { _ = f.Close() }()

	finfo, fstatErr := f.Stat()
	if fstatErr != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return PathEntry{}, true, nil
	}
	checkedSize := finfo.Size()
	if checkedSize < 0 || checkedSize > limit {
		return PathEntry{}, true, nil
	}
	if s.beforeCaptureRead != nil {
		s.beforeCaptureRead()
	}
	data, readErr := io.ReadAll(io.LimitReader(f, checkedSize+1))
	if readErr != nil {
		return PathEntry{}, true, nil
	}
	if int64(len(data)) != checkedSize {
		return PathEntry{}, true, nil
	}
	digest := sourceblob.ContentSHA(data)
	objectRel, storedSize, oids, err := s.objects.Put(ctx, digest, data)
	if err != nil {
		return PathEntry{}, false, err
	}
	s.pendingObject = checkpointrefs.Object{SHA256: digest, Rel: objectRel, StoredSize: storedSize, GitSHA1: oids.SHA1, GitSHA256: oids.SHA256}
	return PathEntry{
		Op:     OpSnapshot,
		SHA256: digest,
		Size:   checkedSize,
		Mode:   uint32(finfo.Mode().Perm()),
	}, false, nil
}

// Load reads a sealed manifest.
func (s *Store) Load(ctx context.Context, sessionID, anchorMessageID string) (*Manifest, error) {
	if s == nil {
		return nil, checkpointrefs.ErrMissing
	}
	if _, ok := s.anchorDir(sessionID, anchorMessageID); !ok {
		return nil, checkpointrefs.ErrMissing
	}
	saved, prior := s.rootKeys()
	raw, err := s.references.ReadCheckpoint(ctx, saved, sessionID, anchorMessageID)
	if errors.Is(err, checkpointrefs.ErrMissing) && prior != saved {
		raw, err = s.references.ReadCheckpoint(ctx, prior, sessionID, anchorMessageID)
	}
	if err != nil {
		return nil, err
	}
	man, err := decodeManifestWithTruncatedMarker(raw, s.stateRoot, []string{s.projectDir}, sessionID, anchorMessageID)
	if err != nil {
		return nil, err
	}
	man.ProjectDir = s.projectDir
	return man, nil
}

// DropAnchor removes an anchor and releases its shared content references.
func (s *Store) DropAnchor(ctx context.Context, sessionID, anchorMessageID string) error {
	if s == nil {
		return nil
	}
	anchorMessageID = strings.TrimSpace(anchorMessageID)
	if anchorMessageID == "" {
		return nil
	}
	dir, ok := s.anchorDir(sessionID, anchorMessageID)
	if !ok {
		return nil
	}
	if err := s.references.DropCheckpoint(ctx, sessionID, anchorMessageID); err != nil {
		return err
	}
	return bloblifecycle.RemoveTree(s.stateRoot, dir)
}

// ListSessions returns the session ids that have a checkpoint directory.
func (s *Store) ListSessions() ([]string, error) {
	if s == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(s.anchorsRoot())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// DropSession removes every checkpoint for a session.
func (s *Store) DropSession(ctx context.Context, sessionID string) error {
	if s == nil {
		return nil
	}
	dir, ok := s.sessionDir(sessionID)
	if !ok {
		return nil
	}
	if err := s.references.DropCheckpoint(ctx, sessionID, ""); err != nil {
		return err
	}
	return bloblifecycle.RemoveTree(s.stateRoot, dir)
}

func (s *Store) rootKeys() (saved, prior string) {
	return enginepaths.SavedRootKey(s.projectDir), enginepaths.ProjectKey(s.projectDir)
}

// RootKeys names what the checkpoints of a root may be saved under: the key of
// its path as stored, and the keys of the folder it names now. Earlier versions
// saved under the folder, and while the folder behind a link is away the link
// and the folder have keys of their own. It is false when the path cannot be
// resolved.
func RootKeys(projectDir string) ([]string, bool) {
	keys := []string{enginepaths.SavedRootKey(projectDir)}
	add := func(key string) {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	add(enginepaths.ProjectKey(projectDir))
	folder, resolved := fspath.CanonicalPathOrMissing(projectDir)
	if resolved {
		add(enginepaths.ProjectKey(folder))
	}
	return keys, resolved
}

// RemoveRootCheckpoints deletes the checkpoint files saved under keys.
func RemoveRootCheckpoints(stateRoot string, keys []string) error {
	if strings.TrimSpace(stateRoot) == "" {
		return nil
	}
	var errs []error
	for _, key := range keys {
		errs = append(errs, bloblifecycle.RemoveTree(stateRoot, filepath.Join(enginepaths.SessionCheckpointsRootUnder(stateRoot), key)))
	}
	return errors.Join(errs...)
}

// ReconcileRoots removes checkpoint trees for source roots that are
// no longer attached to any durable project. While a root cannot be resolved,
// any tree may be its own, and all stay.
func ReconcileRoots(stateRoot string, liveProjectDirs []string) (int, error) {
	if strings.TrimSpace(stateRoot) == "" {
		return 0, fmt.Errorf("checkpoint reconciliation requires state root")
	}
	root := enginepaths.SessionCheckpointsRootUnder(stateRoot)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	live := make(map[string]struct{}, len(liveProjectDirs))
	for _, dir := range liveProjectDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		keys, resolved := RootKeys(dir)
		if !resolved {
			slog.Warn("orphan checkpoints kept: a project root cannot be resolved", "path", dir)
			return 0, nil
		}
		for _, key := range keys {
			live[key] = struct{}{}
		}
	}
	var removed int
	var errs []error
	for _, entry := range entries {
		if _, ok := live[entry.Name()]; ok {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if err := bloblifecycle.RemoveTree(stateRoot, path); err != nil {
			errs = append(errs, fmt.Errorf("remove orphan checkpoint root %s: %w", path, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

func (s *Store) ProjectDir() string { return s.projectDir }
