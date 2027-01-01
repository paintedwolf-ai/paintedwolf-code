package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitstate"
)

// IndexEntry is one index change a "stage" operation makes: new content at
// stage 0, a removal, or an unmerged path's base, ours and theirs stages.
// The work tree is never touched.
type IndexEntry struct {
	Path string
	// Mode is the index mode for written stages: "100644", "100755" or "120000".
	Mode    string
	Content []byte
	// ObjectID reuses an existing blob without reading or rewriting its bytes.
	ObjectID string
	Remove   bool
	// Stages, when set, records a conflict: stages 1, 2 and 3 in order; a nil
	// side is absent from that stage.
	Stages *[3][]byte
}

// ExpectedIndexEntry describes one index record a "stage" caller observed
// before computing its index changes.
type ExpectedIndexEntry struct {
	Path     string
	Stage    int
	Mode     string
	ObjectID string
}

// indexOnly reports kinds that change the index and never the work tree.
func (r OperationRequest) indexOnly() bool { return r.Kind == "add" || r.Kind == "stage" }

// stageEntries validates a stage request; its paths scope the rehearsal.
func (p *operationPlan) stageEntries() error {
	r := p.request
	if len(r.Entries) == 0 {
		return operationRefusal(RefusedPathsRequired)
	}
	if r.ExpectedEntries == nil {
		return operationRefusal(RefusedIndexEntryInvalid)
	}
	paths := make([]string, 0, len(r.Entries))
	for _, entry := range r.Entries {
		if strings.ContainsRune(entry.Path, 0) {
			return operationRefusal(RefusedPathOutsideRepository, entry.Path)
		}
		if !entry.Remove && entry.Mode != "100644" && entry.Mode != "100755" && entry.Mode != "120000" {
			return operationRefusal(RefusedIndexEntryInvalid, entry.Path)
		}
		if entry.ObjectID != "" && (!validObjectID(entry.ObjectID) || entry.Content != nil || entry.Stages != nil || entry.Remove) {
			return operationRefusal(RefusedIndexEntryInvalid, entry.Path)
		}
		paths = append(paths, entry.Path)
	}
	if len(uniquePaths(paths)) != len(paths) {
		return operationRefusal(RefusedIndexEntryInvalid)
	}
	if err := validRepositoryPaths(paths, false); err != nil {
		return err
	}
	expected, err := expectedOperationIndex(r.ExpectedEntries)
	if err != nil {
		return err
	}
	p.request.Paths = paths
	p.expectedStageBefore = filterStageScope(expected, paths)
	return nil
}

func expectedOperationIndex(entries []ExpectedIndexEntry) (operationIndex, error) {
	out := make(operationIndex, len(entries))
	for _, entry := range entries {
		if entry.Path == "" || strings.ContainsRune(entry.Path, 0) {
			return nil, operationRefusal(RefusedPathOutsideRepository, entry.Path)
		}
		if err := validRepositoryPaths([]string{entry.Path}, false); err != nil {
			return nil, err
		}
		if entry.Stage < 0 || entry.Stage > 3 {
			return nil, operationRefusal(RefusedIndexEntryInvalid, entry.Path)
		}
		if entry.Mode != "100644" && entry.Mode != "100755" && entry.Mode != "120000" && entry.Mode != "160000" {
			return nil, operationRefusal(RefusedIndexEntryInvalid, entry.Path)
		}
		if !validObjectID(entry.ObjectID) {
			return nil, operationRefusal(RefusedIndexEntryInvalid, entry.Path)
		}
		mode, err := strconv.ParseUint(entry.Mode, 8, 32)
		if err != nil {
			return nil, operationRefusal(RefusedIndexEntryInvalid, entry.Path)
		}
		out[operationIndexKey{path: entry.Path, stage: entry.Stage}] = operationIndexEntry{
			oid:  entry.ObjectID,
			mode: indexModeToFileMode(uint32(mode)),
		}
	}
	return out, nil
}

// runStage writes each entry's blobs and replaces its index entries. Removed
// and conflicted paths leave stage 0 first, as update-index requires.
func (p *operationPlan) runStage(effect gitstate.Effect, dir string) ([]byte, int, error) {
	var removals []string
	var info bytes.Buffer
	for _, entry := range p.request.Entries {
		if entry.Remove || entry.Stages != nil {
			removals = append(removals, entry.Path)
		}
		if entry.Remove {
			continue
		}
		if entry.ObjectID != "" {
			out, code, err := gitexec.Run(effect, dir, []string{"--no-replace-objects", "cat-file", "-t", entry.ObjectID}, p.opts)
			if err != nil || code != 0 {
				return out, code, err
			}
			if strings.TrimSpace(string(out)) != "blob" {
				return []byte("index entry requires a blob object"), 1, nil
			}
			fmt.Fprintf(&info, "%s %s 0\t%s\x00", entry.Mode, entry.ObjectID, entry.Path)
			continue
		}
		if entry.Stages == nil {
			oid, out, code, err := p.writeBlob(effect, dir, entry.Content)
			if err != nil || code != 0 {
				return out, code, err
			}
			fmt.Fprintf(&info, "%s %s 0\t%s\x00", entry.Mode, oid, entry.Path)
			continue
		}
		for i, side := range entry.Stages {
			if side == nil {
				continue
			}
			oid, out, code, err := p.writeBlob(effect, dir, side)
			if err != nil || code != 0 {
				return out, code, err
			}
			fmt.Fprintf(&info, "%s %s %d\t%s\x00", entry.Mode, oid, i+1, entry.Path)
		}
	}
	if p.expectedStageBefore == nil {
		return nil, 1, operationRefusal(RefusedIndexEntryInvalid)
	}
	return p.publishStageUnderIndexLock(effect, dir, removals, info.Bytes())
}

func (p *operationPlan) applyStageToIndex(effect gitstate.Effect, dir string, baseOpts gitexec.Opts, removals []string, info []byte) ([]byte, int, error) {
	if len(removals) > 0 {
		out, code, err := gitexec.Change(effect, dir, append([]string{"update-index", "--force-remove", "--"}, removals...), baseOpts)
		if err != nil || code != 0 || len(info) == 0 {
			return out, code, err
		}
	}
	if len(info) == 0 {
		return nil, 0, nil
	}
	opts := baseOpts
	opts.Input = info
	return gitexec.Change(effect, dir, []string{"update-index", "-z", "--index-info"}, opts)
}

func (p *operationPlan) publishStageUnderIndexLock(effect gitstate.Effect, dir string, removals []string, info []byte) ([]byte, int, error) {
	indexPath, err := resolveGitIndexPath(effect, dir, p.opts)
	if err != nil {
		return nil, 1, err
	}
	lockPath := indexPath + ".lock"
	if _, err := fseffect.CreateExclusive(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(lockPath),
		Source:   bytes.NewReader(nil),
		Mode:     0o600,
	}); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, 1, fmt.Errorf("unable to lock git index: %s already exists; another Git command is running or was interrupted — wait for it to finish, or remove %s when no Git process is running: %w", lockPath, lockPath, err)
		}
		return nil, 1, fmt.Errorf("lock git index %s: %w", lockPath, err)
	}
	defer func() { _ = os.Remove(lockPath) }()

	current, err := readStageScopeIndex(effect, dir, p.opts, p.request.Paths)
	if err != nil {
		return nil, 1, err
	}
	if !operationIndexEqual(current, p.expectedStageBefore) {
		return []byte("index changed concurrently"), 1, operationRefusal(RefusedRepositoryChanged)
	}

	scratchDir, err := gitexec.MakeScratch(effect, "git-stage-index-*")
	if err != nil {
		return nil, 1, err
	}
	defer func() { _ = os.RemoveAll(scratchDir) }()
	tempPath := filepath.Join(scratchDir, "index")
	if src, openErr := fseffect.OpenRead(fseffect.PathLocation(indexPath)); openErr == nil {
		_, copyErr := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.Location{Root: scratchDir, Rel: "index"},
			Source:   src,
			Mode:     0o600,
			DirMode:  0o700,
		})
		if closeErr := errors.Join(copyErr, src.Close()); closeErr != nil {
			return nil, 1, closeErr
		}
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return nil, 1, openErr
	}

	stageOpts := p.opts
	stageOpts.IndexFile = tempPath
	out, code, runErr := p.applyStageToIndex(effect, dir, stageOpts, removals, info)
	if runErr != nil || code != 0 {
		return out, code, runErr
	}
	stagedReader, err := fseffect.OpenRead(fseffect.Location{Root: scratchDir, Rel: "index"})
	if err != nil {
		return nil, 1, err
	}
	_, pubErr := fseffect.Replace(fseffect.ReplaceRequest{
		Location:     fseffect.PathLocation(indexPath),
		Source:       stagedReader,
		Mode:         0o644,
		PreserveMode: true,
	})
	if err := errors.Join(pubErr, stagedReader.Close()); err != nil {
		return nil, 1, err
	}
	return out, 0, nil
}

func resolveGitIndexPath(ctx context.Context, dir string, opts gitexec.Opts) (string, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"rev-parse", "--git-path", "index"}, opts)
	if err != nil || code != 0 {
		return "", fmt.Errorf("resolve git index path: %w (%s)", err, bytes.TrimSpace(out))
	}
	rel := strings.TrimSpace(string(out))
	if rel == "" {
		return "", fmt.Errorf("empty git index path")
	}
	if filepath.IsAbs(rel) {
		return filepath.Clean(rel), nil
	}
	return filepath.Join(dir, rel), nil
}

// ReadStageScope reads every index record in the stage scope of paths: each
// exact path, every entry below it, and every ancestor file that a stage of
// paths would displace. Callers capture this slice when computing their stage
// request and pass it verbatim as OperationRequest.ExpectedEntries.
func ReadStageScope(ctx context.Context, root string, paths ...string) ([]ExpectedIndexEntry, error) {
	if len(paths) == 0 {
		return []ExpectedIndexEntry{}, nil
	}
	idx, err := readStageScopeIndex(ctx, root, hermeticOpts(0), paths)
	if err != nil {
		return nil, err
	}
	out := make([]ExpectedIndexEntry, 0, len(idx))
	for k, v := range idx {
		out = append(out, ExpectedIndexEntry{
			Path:     k.path,
			Stage:    k.stage,
			Mode:     operationIndexModeString(v.mode),
			ObjectID: v.oid,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Stage < out[j].Stage
	})
	return out, nil
}

func operationIndexModeString(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "120000"
	case mode&os.ModeDir != 0:
		return "160000"
	case mode&0o111 != 0:
		return "100755"
	default:
		return "100644"
	}
}

func readStageScopeIndex(ctx context.Context, dir string, opts gitexec.Opts, paths []string) (operationIndex, error) {
	if opts.IndexFile == "" && ctx.Err() == nil {
		fast, ok, err := readOperationIndexFastWithLimit(dir, maxFastOperationIndexBytes)
		if err != nil {
			return nil, err
		}
		if ok {
			return filterStageScope(fast, paths), nil
		}
	}
	entries, err := readOperationIndex(ctx, dir, opts, stageScopeQueryPaths(paths)...)
	if err != nil {
		return nil, err
	}
	return filterStageScope(entries, paths), nil
}

func stageScopeQueryPaths(paths []string) []string {
	expanded := make([]string, 0, len(paths))
	for _, p := range paths {
		expanded = append(expanded, p)
		for i := strings.IndexByte(p, '/'); i >= 0; {
			expanded = append(expanded, p[:i])
			next := strings.IndexByte(p[i+1:], '/')
			if next < 0 {
				break
			}
			i += 1 + next
		}
	}
	return uniquePaths(expanded)
}

func filterStageScope(idx operationIndex, paths []string) operationIndex {
	out := operationIndex{}
	for k, v := range idx {
		if inStageScope(k.path, paths) {
			out[k] = v
		}
	}
	return out
}

func inStageScope(entryPath string, paths []string) bool {
	for _, p := range paths {
		if entryPath == p || strings.HasPrefix(entryPath, p+"/") || strings.HasPrefix(p, entryPath+"/") {
			return true
		}
	}
	return false
}

func operationIndexEqual(a, b operationIndex) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func (p *operationPlan) writeBlob(effect gitstate.Effect, dir string, content []byte) (string, []byte, int, error) {
	opts := p.opts
	opts.Input = content
	if opts.Input == nil {
		opts.Input = []byte{}
	}
	var oid bytes.Buffer
	out, code, err := gitexec.ChangeTo(effect, dir, []string{"hash-object", "-w", "--no-filters", "--stdin"}, opts, &oid)
	if err != nil || code != 0 {
		return "", out, code, err
	}
	id := strings.TrimSpace(oid.String())
	if !validObjectID(id) {
		return "", out, 1, fmt.Errorf("malformed object identity from hash-object")
	}
	return id, out, 0, nil
}

// MergeFile merges theirs into ours against base with Git's merge-file and
// returns the merged bytes and the number of conflicts it marked. The
// input roles name both the private files and the conflict markers.
func MergeFile(ctx context.Context, ours, base, theirs []byte) ([]byte, int, error) {
	dir, err := gitexec.MakeScratch(ctx, "git-merge-file-*")
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	names := [3]string{"ours", "base", "theirs"}
	for i, content := range [][]byte{ours, base, theirs} {
		if _, err := fseffect.Replace(fseffect.ReplaceRequest{Location: fseffect.Location{Root: dir, Rel: names[i]}, Source: bytes.NewReader(content), Mode: 0o600, DirMode: 0o700}); err != nil {
			return nil, 0, err
		}
	}
	var merged bytes.Buffer
	args := []string{"merge-file", "-p", "-L", names[0], "-L", names[1], "-L", names[2], "--", names[0], names[1], names[2]}
	out, code, err := gitexec.RunTo(ctx, dir, args, hermeticOpts(0), &merged)
	if err != nil {
		return nil, 0, err
	}
	if code < 0 || code > 127 {
		return nil, 0, fmt.Errorf("merge-file failed: %s", bytes.TrimSpace(out))
	}
	return merged.Bytes(), code, nil
}

// metadataStage preserves blob identities while changing their index paths.
func (r OperationRequest) metadataStage() bool {
	if r.Kind != "stage" {
		return false
	}
	reused := false
	for _, entry := range r.Entries {
		if entry.Remove {
			continue
		}
		if entry.ObjectID == "" {
			return false
		}
		reused = true
	}
	return reused
}
