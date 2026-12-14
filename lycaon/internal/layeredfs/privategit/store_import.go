package privategit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// ImportRepositoryObjects imports loose and packed objects from srcObjectDirs into the
// retained object store, verifies object integrity and commit connectivity for tipOIDs,
// and returns the import metrics and complete set of reachable OIDs + pack identifiers.
func (s *RetainedObjectStore) ImportRepositoryObjects(
	ctx context.Context,
	srcObjectDirs []string,
	tipOIDs []string,
) (InitMetrics, []string, error) {
	return importRepositoryObjectsWithOpener(ctx, s, len(srcObjectDirs), func(i int) (*os.Root, bool, error) {
		return openHostObjectRoot(srcObjectDirs[i])
	}, tipOIDs)
}

func openHostObjectRoot(srcDir string) (*os.Root, bool, error) {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if srcInfo.Mode()&fs.ModeSymlink != 0 || !srcInfo.IsDir() {
		return nil, false, ErrUnauthorizedGitTarget
	}
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	dot, err := srcRoot.Open(".")
	if err != nil {
		_ = srcRoot.Close()
		return nil, false, err
	}
	openedInfo, stErr := dot.Stat()
	_ = dot.Close()
	if stErr != nil {
		_ = srcRoot.Close()
		return nil, false, stErr
	}
	if !openedInfo.IsDir() || !os.SameFile(srcInfo, openedInfo) {
		_ = srcRoot.Close()
		return nil, false, ErrUnauthorizedGitTarget
	}
	return srcRoot, true, nil
}

func openAuthorizedObjectRoot(src authorizedObjectDir) (*os.Root, error) {
	if src.info == nil {
		return nil, ErrUnauthorizedGitTarget
	}
	srcInfo, err := os.Lstat(src.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrUnauthorizedGitTarget
		}
		return nil, err
	}
	if srcInfo.Mode()&fs.ModeSymlink != 0 || !srcInfo.IsDir() || !os.SameFile(src.info, srcInfo) {
		return nil, ErrUnauthorizedGitTarget
	}
	srcRoot, err := os.OpenRoot(src.path)
	if err != nil {
		return nil, err
	}
	dot, err := srcRoot.Open(".")
	if err != nil {
		_ = srcRoot.Close()
		return nil, err
	}
	openedInfo, stErr := dot.Stat()
	_ = dot.Close()
	if stErr != nil {
		_ = srcRoot.Close()
		return nil, stErr
	}
	if !openedInfo.IsDir() || !os.SameFile(srcInfo, openedInfo) || !os.SameFile(src.info, openedInfo) {
		_ = srcRoot.Close()
		return nil, ErrUnauthorizedGitTarget
	}
	return srcRoot, nil
}

func importRepositoryObjectsAuthorized(
	ctx context.Context,
	s *RetainedObjectStore,
	srcObjects []authorizedObjectDir,
	tipOIDs []string,
) (InitMetrics, []string, error) {
	return importRepositoryObjectsWithOpener(ctx, s, len(srcObjects), func(i int) (*os.Root, bool, error) {
		root, err := openAuthorizedObjectRoot(srcObjects[i])
		if err != nil {
			return nil, false, err
		}
		return root, true, nil
	}, tipOIDs)
}

func importRepositoryObjectsWithOpener(
	ctx context.Context,
	s *RetainedObjectStore,
	count int,
	openAt func(i int) (*os.Root, bool, error),
	tipOIDs []string,
) (InitMetrics, []string, error) {
	start := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	var metrics InitMetrics
	var addedPaths []string
	var packNames []string
	var addedPackBases []string
	looseAddedSizes := make(map[string]int64)
	packDstDir := filepath.Join(s.objectsDir, "pack")
	if err := os.MkdirAll(packDstDir, 0o755); err != nil {
		return InitMetrics{}, nil, err
	}
	if err := finalizeInterruptedPackRetirements(ctx, packDstDir); err != nil {
		return InitMetrics{}, nil, err
	}
	preexistingPackBases, err := preexistingPackBasesLocked(s, packDstDir)
	if err != nil {
		return InitMetrics{}, nil, err
	}

	rollback := func() error {
		return s.rollbackImportLocked(ctx, packDstDir, preexistingPackBases, addedPackBases, addedPaths)
	}

	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return InitMetrics{}, nil, errors.Join(err, rollback())
		}
		srcRoot, exists, err := openAt(i)
		if err != nil {
			return InitMetrics{}, nil, errors.Join(err, rollback())
		}
		if !exists {
			continue
		}
		looseAdded, looseErr := importStoreLooseFromRoot(ctx, s, srcRoot, &metrics, looseAddedSizes)
		addedPaths = append(addedPaths, looseAdded...)
		if looseErr != nil {
			_ = srcRoot.Close()
			return InitMetrics{}, nil, errors.Join(looseErr, rollback())
		}

		packsAdded, pNames, newBases, packErr := importStorePacksFromRoot(ctx, s, srcRoot, &metrics)
		_ = srcRoot.Close()
		addedPaths = append(addedPaths, packsAdded...)
		addedPackBases = append(addedPackBases, newBases...)
		if packErr != nil {
			return InitMetrics{}, nil, errors.Join(packErr, rollback())
		}
		packNames = append(packNames, pNames...)
	}

	reachable, err := verifyStoreConnectivity(ctx, s.objectsDir, tipOIDs)
	if err != nil {
		return InitMetrics{}, nil, errors.Join(fmt.Errorf("%w: %w", ErrCorruptObjectStore, err), rollback())
	}
	for oid, sz := range looseAddedSizes {
		recordLooseObjectLocked(s, oid, sz)
	}
	for _, pName := range packNames {
		reachable = append(reachable, "pack:"+pName)
	}

	s.objectsImported.Add(metrics.ObjectsImported)
	s.objectsReused.Add(metrics.ObjectsReused)
	s.bytesImported.Add(metrics.BytesImported)
	s.bytesReused.Add(metrics.BytesReused)
	metrics.Duration = time.Since(start)
	metrics.State = StateReady
	return metrics, reachable, nil
}

func importStoreLooseFromDir(ctx context.Context, s *RetainedObjectStore, srcDir string, m *InitMetrics, looseAddedSizes map[string]int64) ([]string, error) {
	srcRoot, exists, err := openHostObjectRoot(srcDir)
	if err != nil || !exists {
		return nil, err
	}
	defer func() { _ = srcRoot.Close() }()
	return importStoreLooseFromRoot(ctx, s, srcRoot, m, looseAddedSizes)
}

func importStoreLooseFromRoot(ctx context.Context, s *RetainedObjectStore, srcRoot *os.Root, m *InitMetrics, looseAddedSizes map[string]int64) ([]string, error) {
	rootDir, err := srcRoot.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := rootDir.ReadDir(-1)
	_ = rootDir.Close()
	if err != nil {
		return nil, err
	}
	var fanouts []string
	for _, fanout := range entries {
		name := fanout.Name()
		if len(name) != 2 || !isHexString(name) {
			continue
		}
		if fanout.Type()&fs.ModeSymlink != 0 {
			return nil, ErrUnauthorizedGitTarget
		}
		if fanout.IsDir() {
			fanouts = append(fanouts, name)
		}
	}
	if len(fanouts) == 0 {
		return nil, nil
	}
	type looseCand struct {
		oid, srcRel, subDst, dstFile string
	}
	shardFiles := make([][]looseCand, len(fanouts))
	var readErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, name := range fanouts {
		wg.Add(1)
		go func(idx int, shard string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			subDst := filepath.Join(s.objectsDir, strings.ToLower(shard))
			sInfo, sErr := srcRoot.Lstat(shard)
			if sErr != nil {
				errMu.Lock()
				if readErr == nil {
					readErr = mapRootAccessError(sErr)
				}
				errMu.Unlock()
				return
			}
			if sInfo.Mode()&fs.ModeSymlink != 0 || !sInfo.IsDir() {
				errMu.Lock()
				if readErr == nil {
					readErr = ErrUnauthorizedGitTarget
				}
				errMu.Unlock()
				return
			}
			subDir, rErr := srcRoot.Open(shard)
			if rErr != nil {
				errMu.Lock()
				if readErr == nil {
					readErr = mapRootAccessError(rErr)
				}
				errMu.Unlock()
				return
			}
			openedInfo, stErr := subDir.Stat()
			if stErr != nil || !openedInfo.IsDir() || !os.SameFile(sInfo, openedInfo) {
				_ = subDir.Close()
				errMu.Lock()
				if readErr == nil {
					if stErr != nil {
						readErr = stErr
					} else {
						readErr = ErrUnauthorizedGitTarget
					}
				}
				errMu.Unlock()
				return
			}
			files, rErr := subDir.ReadDir(-1)
			_ = subDir.Close()
			if rErr != nil {
				errMu.Lock()
				if readErr == nil {
					readErr = rErr
				}
				errMu.Unlock()
				return
			}
			var list []looseCand
			for _, f := range files {
				if len(f.Name()) != 38 || !isHexString(f.Name()) {
					continue
				}
				if f.Type()&fs.ModeSymlink != 0 || (!f.IsDir() && !f.Type().IsRegular()) {
					errMu.Lock()
					if readErr == nil {
						readErr = ErrUnauthorizedGitTarget
					}
					errMu.Unlock()
					return
				}
				if !f.IsDir() {
					list = append(list, looseCand{
						oid:     strings.ToLower(shard + f.Name()),
						srcRel:  filepath.Join(shard, f.Name()),
						subDst:  subDst,
						dstFile: filepath.Join(subDst, strings.ToLower(f.Name())),
					})
				}
			}
			shardFiles[idx] = list
		}(i, name)
	}
	wg.Wait()
	if readErr != nil {
		return nil, readErr
	}
	var toCopy []looseCand
	for _, list := range shardFiles {
		for _, c := range list {
			if dInfo, dErr := os.Stat(c.dstFile); dErr == nil {
				m.ObjectsReused++
				m.BytesReused += dInfo.Size()
				if _, known := s.stock.looseSizes[c.oid]; !known {
					looseAddedSizes[c.oid] = dInfo.Size()
				}
				continue
			}
			if err := os.MkdirAll(c.subDst, 0o755); err != nil {
				return nil, err
			}
			toCopy = append(toCopy, c)
		}
	}
	if len(toCopy) == 0 {
		return nil, nil
	}
	if ctx.Value(gcTestHooksKey{}) != nil || len(toCopy) == 1 {
		var added []string
		for _, c := range toCopy {
			n, published, cErr := copyFileAtomicReadOnlyFromRoot(ctx, srcRoot, c.srcRel, c.dstFile, maxStoreObjectBytes)
			if published {
				added = append(added, c.dstFile)
			}
			if cErr != nil {
				return added, cErr
			}
			looseAddedSizes[c.oid] = n
			m.ObjectsImported++
			m.BytesImported += n
		}
		return added, nil
	}
	var added []string
	var copyErr error
	for _, c := range toCopy {
		wg.Add(1)
		go func(cand looseCand) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			n, published, cErr := copyFileAtomicReadOnlyFromRoot(ctx, srcRoot, cand.srcRel, cand.dstFile, maxStoreObjectBytes)
			errMu.Lock()
			defer errMu.Unlock()
			if published {
				added = append(added, cand.dstFile)
			}
			if cErr != nil {
				if copyErr == nil {
					copyErr = cErr
				}
				return
			}
			looseAddedSizes[cand.oid] = n
			m.ObjectsImported++
			m.BytesImported += n
		}(c)
	}
	wg.Wait()
	return added, copyErr
}

func importStorePacksFromDir(ctx context.Context, s *RetainedObjectStore, srcDir string, m *InitMetrics) ([]string, []string, []string, error) {
	srcRoot, exists, err := openHostObjectRoot(srcDir)
	if err != nil || !exists {
		return nil, nil, nil, err
	}
	defer func() { _ = srcRoot.Close() }()
	return importStorePacksFromRoot(ctx, s, srcRoot, m)
}

func importStorePacksFromRoot(ctx context.Context, s *RetainedObjectStore, srcRoot *os.Root, m *InitMetrics) ([]string, []string, []string, error) {
	packInfo, err := srcRoot.Lstat("pack")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, mapRootAccessError(err)
	}
	if packInfo.Mode()&fs.ModeSymlink != 0 || !packInfo.IsDir() {
		return nil, nil, nil, ErrUnauthorizedGitTarget
	}
	packDirFile, err := srcRoot.Open("pack")
	if err != nil {
		return nil, nil, nil, mapRootAccessError(err)
	}
	openedPackInfo, stErr := packDirFile.Stat()
	if stErr != nil || !openedPackInfo.IsDir() || !os.SameFile(packInfo, openedPackInfo) {
		_ = packDirFile.Close()
		if stErr != nil {
			return nil, nil, nil, stErr
		}
		return nil, nil, nil, ErrUnauthorizedGitTarget
	}
	entries, err := packDirFile.ReadDir(-1)
	_ = packDirFile.Close()
	if err != nil {
		return nil, nil, nil, err
	}
	packDstDir := filepath.Join(s.objectsDir, "pack")
	if err := os.MkdirAll(packDstDir, 0o755); err != nil {
		return nil, nil, nil, err
	}
	if err := finalizeInterruptedPackRetirements(ctx, packDstDir); err != nil {
		return nil, nil, nil, err
	}
	var added []string
	var packNames []string
	var addedPackBases []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "pack-") {
			continue
		}
		ext := filepath.Ext(e.Name())
		if ext != ".pack" && ext != ".idx" && ext != ".rev" {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 || !e.Type().IsRegular() {
			return added, packNames, addedPackBases, ErrUnauthorizedGitTarget
		}
		base := strings.TrimSuffix(e.Name(), ext)
		if ext == ".pack" {
			packNames = append(packNames, base)
		}
		srcRel := filepath.Join("pack", e.Name())
		dstFile := filepath.Join(packDstDir, e.Name())
		info, sErr := srcRoot.Lstat(srcRel)
		if sErr != nil {
			return added, packNames, addedPackBases, mapRootAccessError(sErr)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return added, packNames, addedPackBases, ErrUnauthorizedGitTarget
		}
		if _, dErr := os.Stat(dstFile); dErr == nil {
			if ext == ".pack" {
				m.ObjectsReused++
			}
			m.BytesReused += info.Size()
			continue
		}
		n, published, cErr := copyFileAtomicReadOnlyFromRoot(ctx, srcRoot, srcRel, dstFile, maxStoreObjectBytes)
		if published {
			added = append(added, dstFile)
		}
		if cErr != nil {
			return added, packNames, addedPackBases, cErr
		}
		if ext == ".pack" {
			m.ObjectsImported++
		}
		m.BytesImported += n
	}
	if len(packNames) > 0 {
		dstObjRoot, rErr := os.OpenRoot(s.objectsDir)
		if rErr != nil {
			return added, packNames, addedPackBases, rErr
		}
		defer func() { _ = dstObjRoot.Close() }()
		for _, base := range packNames {
			_, hasFull := s.stock.packOIDs[base]
			_, hasCompact := s.stock.compactPacks[base]
			if !hasFull && !hasCompact {
				packRel := filepath.Join("pack", base+".pack")
				idxRel := filepath.Join("pack", base+".idx")
				pInfo, pErr := dstObjRoot.Lstat(packRel)
				iInfo, iErr := dstObjRoot.Lstat(idxRel)
				if pErr != nil || iErr != nil {
					return added, packNames, addedPackBases, fmt.Errorf("%w: missing pack or index for %s", ErrCorruptObjectStore, base)
				}
				oids, comp, err := parsePackAndIndexOIDsFromRoot(ctx, s.rootDir, dstObjRoot, packRel, idxRel, pInfo.Size())
				if err != nil {
					return added, packNames, addedPackBases, fmt.Errorf("%w: verify pack %s: %w", ErrCorruptObjectStore, base, err)
				}
				addedPackBases = append(addedPackBases, base)
				recordPackLocked(s, base, pInfo.Size()+iInfo.Size(), oids, comp)
			}
		}
	}
	return added, packNames, addedPackBases, nil
}

func listPackIndexOIDsFromRoot(ctx context.Context, workDir string, objRoot *os.Root, idxRel string) (map[string]struct{}, error) {
	rawIdx, _, err := readBoundedRegularFromRoot(objRoot, idxRel, maxPackIndexBytes)
	if err != nil {
		return nil, err
	}
	return listPackIndexOIDsFromBytes(ctx, workDir, rawIdx)
}

func listPackIndexOIDsFromBytes(ctx context.Context, workDir string, rawIdx []byte) (map[string]struct{}, error) {
	out, code, err := gitexec.Run(ctx, workDir, []string{"show-index"}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Input:   rawIdx,
	})
	if err != nil || code != 0 {
		return nil, fmt.Errorf("git show-index exit %d: %w (%s)", code, err, strings.TrimSpace(string(out)))
	}
	res := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && len(fields[1]) == 40 && isHexString(fields[1]) {
			res[strings.ToLower(fields[1])] = struct{}{}
		}
	}
	return res, nil
}

func verifyStoreConnectivity(ctx context.Context, objectsDir string, tipOIDs []string) ([]string, error) {
	if len(tipOIDs) == 0 {
		return nil, nil
	}
	var uniqueTips []string
	seenTip := make(map[string]struct{}, len(tipOIDs))
	for _, raw := range tipOIDs {
		oid := strings.ToLower(strings.TrimSpace(raw))
		if len(oid) == 40 && isHexString(oid) {
			if _, ok := seenTip[oid]; !ok {
				seenTip[oid] = struct{}{}
				uniqueTips = append(uniqueTips, oid)
			}
		}
	}
	if len(uniqueTips) == 0 {
		return nil, nil
	}
	tmpRepo, err := os.MkdirTemp(filepath.Dir(objectsDir), "verify-repo-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpRepo) }()

	for _, sub := range []string{"objects/info", "objects/pack", "refs"} {
		if err := os.MkdirAll(filepath.Join(tmpRepo, sub), 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(tmpRepo, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmpRepo, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"), 0o600); err != nil {
		return nil, err
	}
	altFile := filepath.Join(tmpRepo, "objects", "info", "alternates")
	if err := os.WriteFile(altFile, []byte(objectsDir+"\n"), 0o600); err != nil {
		return nil, err
	}

	var stdinBuf bytes.Buffer
	for _, rev := range uniqueTips {
		stdinBuf.WriteString(rev)
		stdinBuf.WriteByte('\n')
	}
	revSink := &revListObjectSink{
		seen: make(map[string]struct{}, len(uniqueTips)),
		oids: append([]string(nil), uniqueTips...),
	}
	for _, t := range uniqueTips {
		revSink.seen[t] = struct{}{}
	}
	out, code, err := gitexec.RunTo(ctx, tmpRepo, []string{"rev-list", "--objects", "--stdin"}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Input:   stdinBuf.Bytes(),
	}, revSink)
	revSink.flush()
	if err != nil || code != 0 {
		return nil, fmt.Errorf("rev-list connectivity failed (exit %d): %w: %s", code, err, strings.TrimSpace(string(out)))
	}
	return revSink.oids, nil
}

type revListObjectSink struct {
	rem  []byte
	seen map[string]struct{}
	oids []string
}

func (s *revListObjectSink) Write(p []byte) (int, error) {
	s.rem = append(s.rem, p...)
	for {
		nl := bytes.IndexByte(s.rem, '\n')
		if nl < 0 {
			break
		}
		s.parseLine(s.rem[:nl])
		s.rem = s.rem[nl+1:]
	}
	return len(p), nil
}

func (s *revListObjectSink) flush() {
	if len(s.rem) > 0 {
		s.parseLine(s.rem)
		s.rem = nil
	}
}

func (s *revListObjectSink) parseLine(line []byte) {
	fields := bytes.Fields(line)
	if len(fields) > 0 && len(fields[0]) == 40 {
		oid := strings.ToLower(string(fields[0]))
		if isHexString(oid) {
			if _, ok := s.seen[oid]; !ok {
				s.seen[oid] = struct{}{}
				s.oids = append(s.oids, oid)
			}
		}
	}
}

// preexistingPackBasesLocked names the complete packs the store held before an import began, from its
// stock and from the pack directory.
func preexistingPackBasesLocked(s *RetainedObjectStore, packDstDir string) (map[string]struct{}, error) {
	preexistingPackBases := make(map[string]struct{}, len(s.stock.packOIDs)+len(s.stock.compactPacks))
	for base := range s.stock.packOIDs {
		preexistingPackBases[base] = struct{}{}
	}
	for base := range s.stock.compactPacks {
		preexistingPackBases[base] = struct{}{}
	}
	pEntries, rErr := os.ReadDir(packDstDir)
	if rErr != nil {
		return nil, fmt.Errorf("privategit: read store pack dir %s for pre-import provenance: %w", packDstDir, rErr)
	}
	hasPrePack := make(map[string]bool)
	hasPreIdx := make(map[string]bool)
	for _, pe := range pEntries {
		if pe.IsDir() || !strings.HasPrefix(pe.Name(), "pack-") {
			continue
		}
		ext := filepath.Ext(pe.Name())
		base := strings.TrimSuffix(pe.Name(), ext)
		switch ext {
		case ".pack":
			hasPrePack[base] = true
		case ".idx":
			hasPreIdx[base] = true
		}
	}
	for base := range hasPrePack {
		if hasPreIdx[base] {
			preexistingPackBases[base] = struct{}{}
		}
	}
	return preexistingPackBases, nil
}

// rollbackImportLocked undoes an interrupted import: the packs and loose objects it added leave the
// store, durably and in an order a crash at any step can resume.
func (s *RetainedObjectStore) rollbackImportLocked(ctx context.Context, packDstDir string, preexistingPackBases map[string]struct{}, addedPackBases, addedPaths []string) error {
	var rbErrs []error

	// S0: Derive ordered unique slice R of newly created pack bases from pre-import transaction provenance:
	// a base enters R only if it was NOT in preexistingPackBases at the start of this import (so both
	// partial-pair failures before recordPackLocked and post-recordPackLocked failures on newly created
	// bases retire as a unit, while a newly added auxiliary .rev companion of a preexisting base is
	// unlinked individually in S3 without retiring the preexisting .pack/.idx pair).
	seenBases := make(map[string]struct{}, len(addedPackBases))
	for _, base := range addedPackBases {
		if _, preexisted := preexistingPackBases[base]; !preexisted && strings.HasPrefix(base, "pack-") {
			seenBases[base] = struct{}{}
		}
	}
	for _, p := range addedPaths {
		if filepath.Dir(p) == packDstDir {
			ext := filepath.Ext(filepath.Base(p))
			base := strings.TrimSuffix(filepath.Base(p), ext)
			if _, preexisted := preexistingPackBases[base]; !preexisted && strings.HasPrefix(base, "pack-") {
				seenBases[base] = struct{}{}
			}
		}
	}
	R := make([]string, 0, len(seenBases))
	for base := range seenBases {
		R = append(R, base)
	}
	sort.Strings(R)

	// Drop in-memory stock entries for R immediately on rollback entry so a live store instance
	// never advertises unverified candidate objects in HasObject/Metrics/createStoreLease even if
	// S1 intent publication or Barrier-1 fails before reopen/GC reconciliation.
	for _, base := range R {
		removePackLocked(s, base)
	}

	// S1: Publish recovery intent + Barrier-1 BEFORE any destructive companion unlink.
	// If any marker write or Barrier-1 directory sync fails, stop immediately with zero unlinks.
	if len(R) > 0 {
		for _, base := range R {
			if err := gcBeforeRollbackMarkerWrite(ctx, packDstDir, base); err != nil {
				rbErrs = append(rbErrs, fmt.Errorf("rollback interrupted before marker write %s: %w", base, err))
				return errors.Join(rbErrs...)
			}
			if err := writeDurablePackRetirementMarker(packDstDir, base); err != nil {
				rbErrs = append(rbErrs, fmt.Errorf("stage rollback retirement marker %s: %w", base, err))
				return errors.Join(rbErrs...)
			}
		}
		if syncErr := syncStoreDirectoryCtx(ctx, packDstDir); syncErr != nil {
			rbErrs = append(rbErrs, fmt.Errorf("sync rollback retirement intent %s: %w", packDstDir, syncErr))
			return errors.Join(rbErrs...)
		}
	}

	// S3: Unlink newly added loose object files (outside packDstDir) and any newly added
	// auxiliary companion (e.g. .rev) belonging to a preexisting pack base not in R.
	needPackDirSync := false
	for _, p := range addedPaths {
		dir := filepath.Dir(p)
		if dir == packDstDir {
			ext := filepath.Ext(filepath.Base(p))
			base := strings.TrimSuffix(filepath.Base(p), ext)
			if _, retiringWholeBase := seenBases[base]; retiringWholeBase {
				continue
			}
		}
		if hookErr := gcBeforeRollbackUnlink(ctx, p); hookErr != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback interrupted before unlinking %s: %w", p, hookErr))
			return errors.Join(rbErrs...)
		}
		if rmErr := removeStoreFile(ctx, p); rmErr != nil && !os.IsNotExist(rmErr) {
			rbErrs = append(rbErrs, fmt.Errorf("rollback remove %s: %w", p, rmErr))
		} else if dir == packDstDir {
			needPackDirSync = true
		} else if rem, rErr := os.ReadDir(dir); rErr == nil && len(rem) == 0 {
			_ = os.Remove(dir)
		}
	}
	if needPackDirSync && len(R) == 0 {
		if syncErr := syncStoreDirectoryCtx(ctx, packDstDir); syncErr != nil {
			rbErrs = append(rbErrs, fmt.Errorf("sync rollback auxiliary pack companion %s: %w", packDstDir, syncErr))
			return errors.Join(rbErrs...)
		}
	}

	// S4-S7: Delegate pack companion removal, Barrier-2, marker removal, and Barrier-3
	// to finalizeInterruptedPackRetirements. If any step fails, stop before S8 rescan.
	if len(R) > 0 {
		if err := finalizeInterruptedPackRetirements(ctx, packDstDir); err != nil {
			rbErrs = append(rbErrs, err)
			return errors.Join(rbErrs...)
		}
	}

	// S8: Rescan stock from disk only after S1-S7 succeeded cleanly.
	if stockErr := initStockFromDiskLocked(ctx, s); stockErr != nil {
		rbErrs = append(rbErrs, fmt.Errorf("rollback rescan stock: %w", stockErr))
	}
	return errors.Join(rbErrs...)

}
