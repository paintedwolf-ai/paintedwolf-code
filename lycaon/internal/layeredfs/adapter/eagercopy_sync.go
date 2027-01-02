package adapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// CaptureStats counts what one stat capture did. An unchanged file adds to EntriesWalked and nothing
// else: its stat proves it, and its content is never opened.
type CaptureStats struct {
	EntriesWalked    int64 `json:"entries_walked"`
	StatCandidates   int64 `json:"stat_candidates"`
	Removed          int64 `json:"removed"`
	ContentBytesRead int64 `json:"content_bytes_read"`
	// Specials names the sockets and pipes the walk met. No capture or change list holds them.
	Specials []layeredfs.QualifiedPath `json:"specials,omitempty"`
	// Repositories names each .git the walk met. No capture or change list holds them.
	Repositories []layeredfs.QualifiedPath `json:"repositories,omitempty"`
}

// statCapture holds a materialized view's capture state. manifest is immutable; current follows what
// the last capture saw, and synced holds what Core holds for each path a capture looked at.
type statCapture struct {
	manifestNS int64
	manifest   map[layeredfs.QualifiedPath]statRecord
	current    map[layeredfs.QualifiedPath]statRecord
	bases      map[layeredfs.QualifiedPath]layeredfs.BaseCapture
	synced     map[layeredfs.QualifiedPath]layeredfs.BaseCapture
	// refreshed names records a capture replaced, whose stat no longer speaks for the base.
	refreshed map[layeredfs.QualifiedPath]struct{}
	pristine  map[string]string
	parents   []layeredfs.ParentLayer
	// basesDir is where Core keeps the bases it holds. A changed file's base goes there from the
	// pristine tree, a clone where the volume allows it.
	basesDir string
	baseSeq  int
	meter    contentMeter
	stats    CaptureStats
	// readOnly keeps an inspection from lending reads. lentModes is where a lease records them.
	readOnly  bool
	lentModes string
	reading   *readLease
}

func newStatCapture(takenNS int64, records []statRecord, roots []PreparedRoot, parents []layeredfs.ParentLayer, backingDir string) (*statCapture, error) {
	basesDir := filepath.Join(backingDir, "bases")
	if resolved, err := filepath.EvalSymlinks(basesDir); err == nil {
		basesDir = resolved
	}
	s := &statCapture{
		basesDir: basesDir, manifestNS: takenNS, parents: parents,
		manifest: make(map[layeredfs.QualifiedPath]statRecord, len(records)),
		bases:    make(map[layeredfs.QualifiedPath]layeredfs.BaseCapture),
		pristine: make(map[string]string, len(roots)),
	}
	for _, rec := range records {
		s.manifest[rec.qualified()] = rec
	}
	for _, r := range roots {
		s.pristine[r.RootID] = r.PristinePath
	}
	if err := s.startFrom(nil); err != nil {
		return nil, err
	}
	return s, nil
}

// startFrom makes the next capture compare with what the view holds now: the project, the parent
// checkpoints over it, and over both the changes Core already has. What a capture would find again
// is not applied twice, and a name below something that is no folder is not part of the view.
func (s *statCapture) startFrom(changes []layeredfs.ChangeEntry) error {
	s.current = make(map[layeredfs.QualifiedPath]statRecord, len(s.manifest))
	s.synced = make(map[layeredfs.QualifiedPath]layeredfs.BaseCapture, len(changes))
	s.refreshed = make(map[layeredfs.QualifiedPath]struct{})
	// over holds what lies over the project. Without a disk stat such a record is always looked at,
	// and contents and attributes are then compared with the full base.
	over := make(map[layeredfs.QualifiedPath]statRecord)
	put := func(qp layeredfs.QualifiedPath, held layeredfs.BaseCapture) {
		over[qp] = statRecord{
			Root: qp.RootID, Rel: qp.Rel, Kind: held.Kind, Mode: uint32(held.Mode), Size: held.Size,
			MtimeNS: held.ModTime.UnixNano(), Ino: held.Ino, LinkTarget: held.LinkTarget,
		}
	}
	fromParents := func(qp layeredfs.QualifiedPath) error {
		pe, ok, err := s.parentEntry(qp)
		if err == nil && ok {
			put(qp, layeredfs.BaseCapture{
				Kind: pe.Kind, Mode: pe.Mode, Size: pe.Size, ModTime: pe.ModTime,
				SHA256: pe.SHA256, LinkTarget: pe.LinkTarget, Xattrs: pe.Xattrs,
			})
		}
		return err
	}
	for _, parent := range s.parents {
		for rootID := range s.pristine {
			entries, err := parentEntriesForRoot(parent, rootID)
			if err != nil {
				return err
			}
			for rel := range entries {
				if err := fromParents(layeredfs.QualifiedPath{RootID: rootID, Rel: rel}); err != nil {
					return err
				}
			}
		}
	}
	if len(s.parents) > 0 {
		for qp := range s.manifest {
			if err := fromParents(qp); err != nil {
				return err
			}
		}
	}
	for _, c := range changes {
		// No capture walks the root folder itself or the repositories Core also holds.
		if c.Path.Rel == "." || slices.Contains(strings.Split(c.Path.Rel, "/"), ".git") {
			continue
		}
		held := layeredfs.BaseCapture{Path: c.Path, Kind: layeredfs.EntryAbsent}
		if !c.Deleted {
			held = layeredfs.BaseCapture{
				Path: c.Path, Kind: c.Kind, Mode: c.Final.Mode, Size: c.Final.Size, ModTime: c.Final.ModTime,
				SHA256: c.Final.SHA256, LinkTarget: c.Final.LinkTarget, Xattrs: cloneXattrMap(c.Final.Xattrs),
			}
		}
		put(c.Path, held)
		s.synced[c.Path] = held
	}
	outside := make(map[layeredfs.QualifiedPath]bool)
	keep := func(qp layeredfs.QualifiedPath, rec statRecord) {
		if rec.Kind != layeredfs.EntryAbsent && !belowNonFolder(over, outside, qp) {
			s.current[qp] = rec
		}
	}
	for qp, rec := range s.manifest {
		if _, replaced := over[qp]; !replaced {
			keep(qp, rec)
		}
	}
	for qp, rec := range over {
		keep(qp, rec)
	}
	return nil
}

// belowNonFolder reports whether over has something other than a folder above qp. known remembers
// the answer for each folder.
func belowNonFolder(over map[layeredfs.QualifiedPath]statRecord, known map[layeredfs.QualifiedPath]bool, qp layeredfs.QualifiedPath) bool {
	dir := layeredfs.QualifiedPath{RootID: qp.RootID, Rel: path.Dir(qp.Rel)}
	if dir.Rel == "." || len(over) == 0 {
		return false
	}
	below, ok := known[dir]
	if !ok {
		rec, there := over[dir]
		below = there && rec.Kind != layeredfs.EntryDirectory || belowNonFolder(over, known, dir)
		known[dir] = below
	}
	return below
}

// statVisit is a walked entry whose stat no longer proves it unchanged.
type statVisit struct {
	qp   layeredfs.QualifiedPath
	path string
	info fs.FileInfo
}

// walkRoot lists a root's candidates in walk order and its records with nothing on disk behind them.
func (s *statCapture) walkRoot(ctx context.Context, rootID, workDir string) ([]statVisit, []statRecord, map[layeredfs.QualifiedPath]struct{}, error) {
	var visits []statVisit
	seen := make(map[layeredfs.QualifiedPath]struct{})
	err := filepath.WalkDir(workDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(workDir, p)
		if err != nil || rel == "." {
			return err
		}
		if d.Name() == ".git" {
			s.stats.Repositories = append(s.stats.Repositories, layeredfs.QualifiedPath{RootID: rootID, Rel: filepath.ToSlash(rel)})
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		qp := layeredfs.QualifiedPath{RootID: rootID, Rel: filepath.ToSlash(rel)}
		s.stats.EntriesWalked++
		// A socket or pipe occupies a name but carries no checkpoint content.
		// Leave a tracked predecessor unseen so capture and inspection both remove it.
		kind := layeredfs.KindFromMode(info.Mode())
		if kind == "" {
			return fmt.Errorf("unsupported file type %v at %s", info.Mode(), p)
		}
		if kind.IsSpecial() {
			s.stats.Specials = append(s.stats.Specials, qp)
			return nil
		}
		if info.IsDir() {
			if err := s.reading.open(qp, info); err != nil {
				return err
			}
		}
		rec, tracked := s.current[qp]
		if tracked && !entryKindMatchesMode(rec.Kind, info.Mode()) {
			return s.noteVisit(&visits, qp, p, info)
		}
		seen[qp] = struct{}{}
		if tracked && rec.unchangedBy(info, s.manifestNS) {
			return nil
		}
		return s.noteVisit(&visits, qp, p, info)
	})
	if err != nil {
		return nil, nil, nil, err
	}
	var gone []statRecord
	for qp, rec := range s.current {
		if qp.RootID != rootID {
			continue
		}
		if _, ok := seen[qp]; !ok {
			gone = append(gone, rec)
		}
	}
	sort.Slice(gone, func(i, j int) bool {
		di, dj := strings.Count(gone[i].Rel, "/"), strings.Count(gone[j].Rel, "/")
		if di != dj {
			return di > dj
		}
		return gone[i].Rel > gone[j].Rel
	})
	return visits, gone, seen, nil
}

func (s *statCapture) noteVisit(visits *[]statVisit, qp layeredfs.QualifiedPath, p string, info fs.FileInfo) error {
	s.stats.StatCandidates++
	*visits = append(*visits, statVisit{qp: qp, path: p, info: info})
	return nil
}

// capture reconciles what a worker did in a materialized tree into Core: only entries whose stat
// differs are looked at, and only those read. A byte copy captures the same way as a clone.
func (s *statCapture) capture(ctx context.Context, view *PreparedView) (err error) {
	endReads, err := s.lendReads(view.Roots)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, endReads()) }()
	s.stats = CaptureStats{}
	before := s.meter.read.Load()
	defer func() { s.stats.ContentBytesRead = s.meter.read.Load() - before }()
	startedNS := time.Now().UnixNano()
	for _, r := range view.Roots {
		if err := s.captureRoot(ctx, view.Core, r, startedNS); err != nil {
			return err
		}
	}
	return nil
}

func (s *statCapture) captureRoot(ctx context.Context, core *layeredfs.Core, r PreparedRoot, startedNS int64) error {
	visits, gone, seen, err := s.walkRoot(ctx, r.RootID, r.WorkspacePath)
	if err != nil {
		return err
	}
	for _, rec := range gone {
		if err := s.removeEntry(ctx, core, rec); err != nil {
			return err
		}
	}
	if err := s.reconcileCoreEntries(core, r.RootID, r.WorkspacePath, seen, &visits); err != nil {
		return err
	}
	for _, v := range visits {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Every state is taken by now, so a file's other name cannot show the mode lent here.
		if err := s.reading.open(v.qp, v.info); err != nil {
			return err
		}
		if err := s.applyVisit(ctx, core, v, startedNS); err != nil {
			return err
		}
	}
	return nil
}

// reconcileCoreEntries aligns Core's private entries (such as those applied
// during checkpoint reconstruction before any stat scan) with disk: unlinks
// private entries absent from disk or of another kind there, and forces a visit
// for any path on disk that Core then holds nothing for.
func (s *statCapture) reconcileCoreEntries(core *layeredfs.Core, rootID, workDir string, seen map[layeredfs.QualifiedPath]struct{}, visits *[]statVisit) error {
	if core == nil {
		return nil
	}
	changes, err := core.EnumerateChanges(false)
	if err != nil {
		return err
	}
	visited := make(map[layeredfs.QualifiedPath]fs.FileInfo, len(*visits))
	for _, v := range *visits {
		visited[v.qp] = v.info
	}
	diskEntry := func(qp layeredfs.QualifiedPath) (string, fs.FileInfo, error) {
		full := filepath.Join(workDir, filepath.FromSlash(qp.Rel))
		if info, ok := visited[qp]; ok {
			return full, info, nil
		}
		info, err := os.Lstat(full)
		return full, info, err
	}
	var missing []layeredfs.ChangeEntry
	var recreated []layeredfs.QualifiedPath
	for _, ce := range changes {
		if ce.Path.RootID != rootID || layeredfs.IsGitMetadataPath(ce.Path.Rel) {
			continue
		}
		_, onDisk := seen[ce.Path]
		if ce.Deleted || ce.Kind == layeredfs.EntryAbsent {
			if onDisk {
				recreated = append(recreated, ce.Path)
			}
			continue
		}
		if !onDisk {
			missing = append(missing, ce)
			continue
		}
		_, info, err := diskEntry(ce.Path)
		if errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, ce)
			continue
		}
		if err != nil {
			return err
		}
		if !entryKindMatchesMode(ce.Kind, info.Mode()) {
			missing = append(missing, ce)
			recreated = append(recreated, ce.Path)
		}
	}
	sort.Slice(missing, func(i, j int) bool {
		di, dj := strings.Count(missing[i].Path.Rel, "/"), strings.Count(missing[j].Path.Rel, "/")
		if di != dj {
			return di > dj
		}
		return missing[i].Path.Rel > missing[j].Path.Rel
	})
	for _, ce := range missing {
		if err := core.Unlink(ce.Path, ce.Kind == layeredfs.EntryDirectory); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		delete(s.synced, ce.Path)
		delete(s.current, ce.Path)
	}
	for _, qp := range recreated {
		// Record that Core holds nothing here, so baseFor does not seed s.synced
		// with the pristine base and skip writing the recreated entry.
		s.synced[qp] = layeredfs.BaseCapture{Path: qp, Kind: layeredfs.EntryAbsent}
		if _, already := visited[qp]; already {
			continue
		}
		full, info, err := diskEntry(qp)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := s.noteVisit(visits, qp, full, info); err != nil {
			return err
		}
	}
	// A directory is applied before what it holds.
	slices.SortStableFunc(*visits, func(a, b statVisit) int { return cmp.Compare(a.qp.Rel, b.qp.Rel) })
	return nil
}

func (s *statCapture) removeEntry(ctx context.Context, core *layeredfs.Core, rec statRecord) error {
	qp := rec.qualified()
	if _, err := s.baseFor(ctx, core, qp); err != nil {
		return err
	}
	rmdir := rec.Kind == layeredfs.EntryDirectory
	if err := core.Unlink(qp, rmdir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.stats.Removed++
	delete(s.current, qp)
	delete(s.synced, qp)
	return nil
}

func (s *statCapture) applyVisit(ctx context.Context, core *layeredfs.Core, v statVisit, startedNS int64) error {
	base, err := s.baseFor(ctx, core, v.qp)
	if err != nil {
		return err
	}
	var rec statRecord
	switch {
	case v.info.IsDir():
		err = syncDirEntry(core, v.qp, v.path, v.info, s.synced)
		rec = recordStat(v.qp.RootID, v.qp.Rel, layeredfs.EntryDirectory, v.info)
	case v.info.Mode()&os.ModeSymlink != 0:
		err = syncSymlinkEntry(core, v.qp, v.path, v.info, s.synced)
		rec = recordStat(v.qp.RootID, v.qp.Rel, layeredfs.EntrySymlink, v.info)
		rec.LinkTarget = s.synced[v.qp].LinkTarget
	case v.info.Mode().IsRegular():
		err = syncRegularEntry(ctx, core, &s.meter, v.qp, v.path, v.info, base, s.synced)
		rec = recordStat(v.qp.RootID, v.qp.Rel, layeredfs.EntryRegular, v.info)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	rec.recordedNS = startedNS
	s.current[v.qp] = rec
	s.refreshed[v.qp] = struct{}{}
	return nil
}

// Inspection reads the same base as capture without registering it or retaining bytes.
func (s *statCapture) effectiveBase(qp layeredfs.QualifiedPath) (layeredfs.BaseCapture, error) {
	if base, ok := s.bases[qp]; ok {
		return base, nil
	}
	pe, ok, err := s.parentEntry(qp)
	if err != nil {
		return layeredfs.BaseCapture{}, err
	}
	if ok {
		if pe.Kind == layeredfs.EntryRegular && pe.BackingAbs == "" {
			return layeredfs.BaseCapture{}, fmt.Errorf("parent layer missing backing file for %v", qp)
		}
		return layeredfs.BaseCapture{
			Path: qp, Layer: layeredfs.LayerParent, Kind: pe.Kind, Mode: pe.Mode,
			Size: pe.Size, ModTime: pe.ModTime, SHA256: pe.SHA256, LinkTarget: pe.LinkTarget,
			Xattrs: cloneXattrMap(pe.Xattrs), CapturedAt: time.Now(), BackingFile: pe.BackingAbs,
		}, nil
	}
	rec, ok := s.manifest[qp]
	if !ok {
		return layeredfs.BaseCapture{}, nil
	}
	full := filepath.Join(s.pristine[rec.Root], filepath.FromSlash(rec.Rel))
	xattrs, err := readPathXattrs(full)
	// An archive can omit an empty directory. Its mode remains in the manifest.
	if err != nil && !(rec.Kind == layeredfs.EntryDirectory && errors.Is(err, fs.ErrNotExist)) {
		return layeredfs.BaseCapture{}, err
	}
	base := layeredfs.BaseCapture{Path: qp, Layer: layeredfs.LayerTrunk, Kind: rec.Kind, Mode: rec.fileMode(),
		ModTime: rec.modTime(), LinkTarget: rec.LinkTarget, Xattrs: xattrs, CapturedAt: time.Now()}
	if rec.Kind == layeredfs.EntryRegular {
		base.BackingFile = full
	}
	return base, nil
}

func (s *statCapture) baseFor(ctx context.Context, core *layeredfs.Core, qp layeredfs.QualifiedPath) (layeredfs.BaseCapture, error) {
	if base, ok := s.bases[qp]; ok {
		return base, nil
	}
	base, err := s.effectiveBase(qp)
	if err != nil || base.Kind == "" {
		return layeredfs.BaseCapture{}, err
	}
	if base.Kind == layeredfs.EntryRegular {
		source := base.BackingFile
		base.BackingFile, err = s.holdBaseBytes(ctx, source)
		if err != nil {
			return layeredfs.BaseCapture{}, err
		}
		if base.SHA256 == "" {
			// The pristine tree is immutable. A parent can move on, so hash its held copy.
			if base.Layer == layeredfs.LayerParent {
				source = base.BackingFile
			}
			base.SHA256, base.Size, err = s.meter.hashFile(ctx, source)
			if err != nil {
				return layeredfs.BaseCapture{}, err
			}
		}
	}
	if core != nil {
		if err := core.RegisterSeedBase(base); err != nil {
			return layeredfs.BaseCapture{}, err
		}
	}
	if base.Kind != layeredfs.EntryAbsent {
		s.bases[qp] = base
		if _, known := s.synced[qp]; !known {
			s.synced[qp] = cloneBaseCaptureRecord(base)
		}
	}
	return base, nil
}

func (s *statCapture) holdBaseBytes(ctx context.Context, pristinePath string) (string, error) {
	s.baseSeq++
	held := filepath.Join(s.basesDir, fmt.Sprintf("pristine-base-%08d", s.baseSeq))
	cloned, err := fileclone.Clone(pristinePath, held)
	if err != nil {
		return "", err
	}
	if !cloned {
		if _, err := s.meter.copyFile(ctx, pristinePath, held, 0o600, 0); err != nil {
			return "", err
		}
	}
	// A clone keeps the pristine tree's read-only mode, and Core clones this file to write to it.
	return held, os.Chmod(held, 0o600)
}

// changedEntries lists what differs from the exact base right now, without touching Core. Unchanged
// stats answer for themselves here too.
func (s *statCapture) changedEntries(ctx context.Context, roots []PreparedRoot) (out []layeredfs.PathChange, err error) {
	endReads, err := s.lendReads(roots)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, endReads()) }()
	s.stats = CaptureStats{}
	before := s.meter.read.Load()
	defer func() { s.stats.ContentBytesRead = s.meter.read.Load() - before }()
	for _, r := range roots {
		changed, err := s.changedInRoot(ctx, r)
		if err != nil {
			return nil, err
		}
		out = append(out, changed...)
	}
	for i, entry := range out {
		if entry.Deleted {
			continue
		}
		baseKind, err := s.effectiveBaseKind(entry.Path)
		if err != nil {
			return nil, err
		}
		out[i].Added = baseKind == layeredfs.EntryAbsent
	}
	slices.SortFunc(out, func(a, b layeredfs.PathChange) int {
		return cmp.Or(cmp.Compare(a.Path.RootID, b.Path.RootID), cmp.Compare(a.Path.Rel, b.Path.Rel))
	})
	return slices.Compact(out), nil
}

func (s *statCapture) changedInRoot(ctx context.Context, r PreparedRoot) ([]layeredfs.PathChange, error) {
	var out []layeredfs.PathChange
	visits, gone, _, err := s.walkRoot(ctx, r.RootID, r.WorkspacePath)
	if err != nil {
		return nil, err
	}
	visited := make(map[layeredfs.QualifiedPath]struct{}, len(visits))
	for _, v := range visits {
		visited[v.qp] = struct{}{}
	}
	for _, rec := range gone {
		if _, replaced := visited[rec.qualified()]; replaced {
			continue
		}
		if _, refreshed := s.refreshed[rec.qualified()]; refreshed {
			continue
		}
		kind, err := s.effectiveBaseKind(rec.qualified())
		if err != nil {
			return nil, err
		}
		if kind != layeredfs.EntryAbsent {
			out = append(out, layeredfs.PathChange{Path: rec.qualified(), Kind: kind, Deleted: true})
		}
	}
	for _, v := range visits {
		if err := s.reading.open(v.qp, v.info); err != nil {
			return nil, err
		}
		differs, err := s.differsFromBase(ctx, v)
		if err != nil {
			return nil, err
		}
		if differs {
			out = append(out, layeredfs.PathChange{Path: v.qp, Kind: layeredfs.KindFromMode(v.info.Mode())})
		}
	}
	captured, err := s.capturedDifferences(ctx, r, visited)
	if err != nil {
		return nil, err
	}
	return append(out, captured...), nil
}

// capturedDifferences answers for paths an earlier capture took in, whose stat now matches the
// capture rather than the base, and for bases it removed.
func (s *statCapture) capturedDifferences(ctx context.Context, r PreparedRoot, visited map[layeredfs.QualifiedPath]struct{}) ([]layeredfs.PathChange, error) {
	var out []layeredfs.PathChange
	root, err := os.OpenRoot(r.WorkspacePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	recheck := func(qp layeredfs.QualifiedPath) error {
		if _, done := visited[qp]; done || qp.RootID != r.RootID {
			return nil
		}
		_, refreshed := s.refreshed[qp]
		if _, tracked := s.current[qp]; tracked && !refreshed {
			return nil
		}
		visited[qp] = struct{}{}
		rel := filepath.FromSlash(qp.Rel)
		info, err := lstatWithoutLinks(root, qp.Rel)
		change := layeredfs.PathChange{Path: qp}
		var differs bool
		switch {
		case errors.Is(err, fs.ErrNotExist), err == nil && layeredfs.KindFromMode(info.Mode()).IsSpecial():
			change.Kind, err = s.effectiveBaseKind(qp)
			change.Deleted = true
			differs = change.Kind != layeredfs.EntryAbsent
		case err == nil:
			change.Kind = layeredfs.KindFromMode(info.Mode())
			if change.Kind == "" {
				return fmt.Errorf("unsupported file type %v at %s", info.Mode(), rel)
			}
			differs, err = s.differsFromBase(ctx, statVisit{qp: qp, path: filepath.Join(r.WorkspacePath, rel), info: info})
		}
		if err != nil {
			return err
		}
		if differs {
			out = append(out, change)
		}
		return nil
	}
	for qp := range s.refreshed {
		if err := recheck(qp); err != nil {
			return nil, err
		}
	}
	for qp := range s.manifest {
		if err := recheck(qp); err != nil {
			return nil, err
		}
	}
	for _, parent := range s.parents {
		entries, err := parentEntriesForRoot(parent, r.RootID)
		if err != nil {
			return nil, err
		}
		for rel := range entries {
			if err := recheck(layeredfs.QualifiedPath{RootID: r.RootID, Rel: rel}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// lstatWithoutLinks finds rel only where every folder above it is a real one. Below a link the same
// name belongs to the link's target, not to the copy.
func lstatWithoutLinks(root *os.Root, rel string) (fs.FileInfo, error) {
	for i, r := range rel {
		if r != '/' {
			continue
		}
		info, err := root.Lstat(filepath.FromSlash(rel[:i]))
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fs.ErrNotExist
		}
	}
	return root.Lstat(filepath.FromSlash(rel))
}

func sameCopyEntry(a, b layeredfs.BaseCapture) bool {
	return a.Kind == b.Kind && a.SHA256 == b.SHA256 && a.LinkTarget == b.LinkTarget &&
		(a.Kind == layeredfs.EntrySymlink || a.Mode.Perm() == b.Mode.Perm()) && xattrsEqual(a.Xattrs, b.Xattrs)
}

func (s *statCapture) differsFromBase(ctx context.Context, v statVisit) (bool, error) {
	base, err := s.effectiveBase(v.qp)
	if err != nil {
		return false, err
	}
	if !entryKindMatchesMode(base.Kind, v.info.Mode()) {
		return true, nil
	}
	disk := layeredfs.BaseCapture{Kind: base.Kind, Mode: v.info.Mode()}
	disk.Xattrs, err = readPathXattrs(v.path)
	if err != nil {
		return false, err
	}
	switch disk.Kind {
	case layeredfs.EntrySymlink:
		disk.LinkTarget, err = os.Readlink(v.path)
	case layeredfs.EntryRegular:
		disk.SHA256, _, err = s.meter.hashFile(ctx, v.path)
		if err == nil && base.SHA256 == "" {
			base.SHA256, _, err = s.meter.hashFile(ctx, base.BackingFile)
		}
	case layeredfs.EntryAbsent, layeredfs.EntryDirectory, layeredfs.EntryFIFO, layeredfs.EntrySocket:
	}
	if err != nil {
		return false, err
	}
	return !sameCopyEntry(disk, base), nil
}

func syncDirEntry(core *layeredfs.Core, qp layeredfs.QualifiedPath, fullPath string, info fs.FileInfo, synced map[layeredfs.QualifiedPath]layeredfs.BaseCapture) error {
	cur, hasSynced := synced[qp]
	if !hasSynced || cur.Kind != layeredfs.EntryDirectory {
		if _, err := core.Mkdir(qp, info.Mode().Perm()); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		synced[qp] = layeredfs.BaseCapture{Path: qp, Kind: layeredfs.EntryDirectory, Mode: fs.ModeDir | info.Mode().Perm()}
	}
	return syncEntryMetadataIfChanged(core, qp, fullPath, info, synced)
}

func syncSymlinkEntry(core *layeredfs.Core, qp layeredfs.QualifiedPath, fullPath string, info fs.FileInfo, synced map[layeredfs.QualifiedPath]layeredfs.BaseCapture) error {
	target, err := os.Readlink(fullPath)
	if err != nil {
		return err
	}
	cur, hasSynced := synced[qp]
	if hasSynced && cur.Kind == layeredfs.EntrySymlink && cur.LinkTarget != target {
		if err := core.Unlink(qp, false); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		delete(synced, qp)
		hasSynced = false
	}
	if !hasSynced || cur.Kind != layeredfs.EntrySymlink {
		if _, err := core.Symlink(target, qp); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			if uErr := core.Unlink(qp, false); uErr != nil && !errors.Is(uErr, os.ErrNotExist) {
				return uErr
			}
			if _, err := core.Symlink(target, qp); err != nil {
				return err
			}
		}
		synced[qp] = layeredfs.BaseCapture{Path: qp, Kind: layeredfs.EntrySymlink, Mode: fs.ModeSymlink | 0o777, Size: int64(len(target)), LinkTarget: target}
	}
	return syncEntryMetadataIfChanged(core, qp, fullPath, info, synced)
}

// syncRegularEntry looks at one file whose stat differs. A hash that matches what Core already holds
// stops here, so a touched file costs a read and no write.
func syncRegularEntry(ctx context.Context, core *layeredfs.Core, meter *contentMeter, qp layeredfs.QualifiedPath, fullPath string, info fs.FileInfo, base layeredfs.BaseCapture, synced map[layeredfs.QualifiedPath]layeredfs.BaseCapture) error {
	cur, hasSynced := synced[qp]
	wasDifferentFromBase := !hasSynced || !sameCopyEntry(cur, base)

	diskSHA, _, err := meter.hashFile(ctx, fullPath)
	if err != nil {
		return err
	}
	if !hasSynced || cur.Kind != layeredfs.EntryRegular || diskSHA != cur.SHA256 {
		raw, err := meter.readFile(fullPath)
		if err != nil {
			return err
		}
		// A background writer may have moved on since the hash; Core records what it was handed.
		diskSHA = sha256Hex(raw)
		if _, err := core.WriteFile(qp, raw, info.Mode().Perm()); err != nil {
			return err
		}
		if !hasSynced || cur.Kind != layeredfs.EntryRegular {
			cur = layeredfs.BaseCapture{Path: qp, Kind: layeredfs.EntryRegular, Mode: info.Mode().Perm()}
		}
		cur.Size, cur.SHA256 = int64(len(raw)), diskSHA
		synced[qp] = cur
	}

	if err := syncEntryMetadataIfChanged(core, qp, fullPath, info, synced); err != nil {
		return err
	}

	after := synced[qp]
	matchesSeedBase := sameCopyEntry(after, base)
	if matchesSeedBase && wasDifferentFromBase {
		if _, err := core.SetAttr(qp, layeredfs.SetAttrRequest{ATime: new(base.ModTime), MTime: new(base.ModTime), NoFollow: true}); err != nil {
			return err
		}
		after.ModTime = base.ModTime
		synced[qp] = after
	}
	return nil
}

func syncEntryMetadataIfChanged(core *layeredfs.Core, qp layeredfs.QualifiedPath, fullPath string, info fs.FileInfo, synced map[layeredfs.QualifiedPath]layeredfs.BaseCapture) error {
	diskXattrs, err := readPathXattrs(fullPath)
	if err != nil {
		return err
	}
	cur := synced[qp]
	if info.Mode()&os.ModeSymlink == 0 && (info.Mode().Perm() != cur.Mode.Perm() || info.Mode().Perm() == 0) {
		if _, err := core.SetAttr(qp, layeredfs.SetAttrRequest{Mode: new(info.Mode().Perm())}); err != nil {
			return err
		}
		cur.Mode = (cur.Mode & fs.ModeType) | info.Mode().Perm()
		synced[qp] = cur
	}
	if !xattrsEqual(diskXattrs, cur.Xattrs) {
		if err := applyXattrDiff(core, qp, diskXattrs); err != nil {
			return err
		}
		cur.Xattrs = cloneXattrMap(diskXattrs)
		synced[qp] = cur
	}
	return nil
}
