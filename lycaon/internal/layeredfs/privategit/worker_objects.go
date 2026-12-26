package privategit

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// ErrMisnamedObject refuses objects whose content does not have the name they are kept under.
// Every worker reads the shared store by name, so such an object would change what another reads.
var ErrMisnamedObject = errors.New("privategit: a Git object does not have the content its name stands for")

// checkedWorkerObjects copies what the store lacks from an object folder a worker can write, has
// Git name each object by its content, and returns the folder holding the copies. Nothing of the
// worker's own naming survives: loose objects must match, and packs get an index of our own.
func checkedWorkerObjects(ctx context.Context, s *RetainedObjectStore, src *os.Root, m *InitMetrics) (_ *os.Root, done func(), err error) {
	check, err := newStandaloneCheckRepo(filepath.Dir(s.objectsDir))
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			check.close()
		}
	}()
	objects := filepath.Join(check.dir, "objects")
	loose, err := copyNewLoose(s, src, objects, m)
	if err != nil {
		return nil, nil, err
	}
	if err := check.requireLooseNames(ctx, loose); err != nil {
		return nil, nil, err
	}
	if err := check.adoptNewPacks(ctx, s, src, m); err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(objects)
	if err != nil {
		return nil, nil, because(CauseStoreFailed, err)
	}
	return root, func() { _ = root.Close(); check.close() }, nil
}

func copyNewLoose(s *RetainedObjectStore, src *os.Root, objects string, m *InitMetrics) ([]string, error) {
	budget := &entryBudget{of: EntriesLooseObjects, limit: maxLooseObjectEntries}
	fanouts, err := collectLooseImportFanouts(src, budget)
	if err != nil {
		return nil, because(CauseRepositoryUnreadable, err)
	}
	var copied []string
	for _, shard := range fanouts {
		candidates, err := scanLooseShardCandidates(src, shard, s.objectsDir, budget)
		if err != nil {
			return nil, because(CauseRepositoryUnreadable, err)
		}
		for _, c := range candidates {
			if info, err := os.Stat(c.dstFile); err == nil {
				m.ObjectsReused++
				m.BytesReused += info.Size()
				continue
			}
			dst := filepath.Join(objects, c.oid[:2], c.oid[2:])
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return nil, because(CauseStoreFailed, err)
			}
			if err := copyBoundedFromRoot(src, c.srcRel, dst); err != nil {
				return nil, err
			}
			copied = append(copied, c.oid)
		}
	}
	return copied, nil
}

// requireLooseNames packs the named loose objects and lets Git name what the pack holds.
func (r *checkRepo) requireLooseNames(ctx context.Context, oids []string) error {
	if len(oids) == 0 {
		return nil
	}
	pack := filepath.Join(r.dir, "loose.pack")
	out, err := os.OpenFile(pack, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return because(CauseStoreFailed, err)
	}
	runErr := r.run(ctx, []string{"pack-objects", "--stdout", "-q", "--window=0"}, gitexec.Opts{Input: []byte(strings.Join(oids, "\n") + "\n")}, out)
	if closeErr := out.Close(); runErr != nil || closeErr != nil {
		if runErr != nil {
			return because(CauseCheckFailed, fmt.Errorf("%w: read new objects: %w", ErrMisnamedObject, errors.Join(runErr, closeErr)))
		}
		return because(CauseStoreFailed, closeErr)
	}
	if _, err := r.indexPack(ctx, pack); err != nil {
		return err
	}
	rawIdx, err := os.ReadFile(strings.TrimSuffix(pack, ".pack") + ".idx")
	if err != nil {
		return because(CauseStoreFailed, err)
	}
	named, err := r.packIndexOIDs(ctx, rawIdx)
	if err != nil {
		return err
	}
	var wrong []string
	for _, oid := range oids {
		if _, ok := named[oid]; !ok {
			wrong = append(wrong, oid)
		}
	}
	if len(wrong) > 0 {
		return because(CauseCheckFailed, fmt.Errorf("%w: %s", ErrMisnamedObject, strings.Join(wrong, ", ")))
	}
	return because(CauseStoreFailed, errors.Join(os.Remove(pack), os.Remove(strings.TrimSuffix(pack, ".pack")+".idx")))
}

// indexPack writes the pack's index from its content and returns the pack's checksum.
func (r *checkRepo) indexPack(ctx context.Context, pack string) (string, error) {
	var out bytes.Buffer
	if err := r.run(ctx, []string{"index-pack", pack}, gitexec.Opts{}, &out); err != nil {
		return "", because(CauseCheckFailed, fmt.Errorf("%w: %w", ErrMisnamedObject, err))
	}
	return strings.TrimSpace(out.String()), nil
}

// adoptNewPacks names each pack by its checksum, as Git does, whatever the worker calls the file.
func (r *checkRepo) adoptNewPacks(ctx context.Context, s *RetainedObjectStore, src *os.Root, m *InitMetrics) error {
	dir, err := openFolderIn(src, "pack")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return because(CauseRepositoryUnreadable, err)
	}
	defer func() { _ = dir.Close() }()
	entries, err := (&entryBudget{of: EntriesPackFiles, limit: maxPackEntries}).list(dir)
	if err != nil {
		return because(CauseRepositoryUnreadable, err)
	}
	packs := filepath.Join(r.dir, "objects", "pack")
	if err := os.MkdirAll(packs, 0o755); err != nil {
		return because(CauseStoreFailed, err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "pack-") || !slices.Contains(packMemberExtensions(), filepath.Ext(e.Name())) {
			continue
		}
		if !e.Type().IsRegular() {
			return because(CauseRepositoryUnreadable, ErrUnauthorizedGitTarget)
		}
		if filepath.Ext(e.Name()) != ".pack" {
			continue
		}
		sum, size, err := packChecksum(dir, e.Name())
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(s.objectsDir, "pack", "pack-"+sum+".pack")); err == nil {
			m.ObjectsReused++
			m.BytesReused += size
			continue
		}
		pack := filepath.Join(packs, "pack-"+sum+".pack")
		if err := copyBoundedFromRoot(dir, e.Name(), pack); err != nil {
			return err
		}
		actual, err := r.indexPack(ctx, pack)
		if err != nil {
			return err
		}
		if actual != sum {
			return because(CauseCheckFailed, fmt.Errorf("%w: pack %s changed while it was read", ErrMisnamedObject, e.Name()))
		}
	}
	return nil
}

const packChecksumBytes = 20

func packChecksum(dir *os.Root, name string) (string, int64, error) {
	in, info, err := openRegularFromRoot(dir, name)
	if err != nil {
		return "", 0, because(CauseRepositoryUnreadable, err)
	}
	defer func() { _ = in.Close() }()
	if info.Size() < packChecksumBytes {
		return "", 0, because(CauseCheckFailed, fmt.Errorf("%w: pack %s is cut short", ErrMisnamedObject, name))
	}
	sum := make([]byte, packChecksumBytes)
	if _, err := in.ReadAt(sum, info.Size()-packChecksumBytes); err != nil {
		return "", 0, because(CauseRepositoryUnreadable, err)
	}
	return hex.EncodeToString(sum), info.Size(), nil
}

func copyBoundedFromRoot(src *os.Root, rel, dst string) error {
	in, _, err := openRegularFromRoot(src, rel)
	if err != nil {
		return because(CauseRepositoryUnreadable, err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return because(CauseStoreFailed, err)
	}
	n, copyErr := io.Copy(out, io.LimitReader(in, maxStoreObjectBytes+1))
	if copyErr == nil && n > maxStoreObjectBytes {
		copyErr = because(CauseRepositoryUnreadable, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxStoreObjectBytes))
	}
	return copyFailed(errors.Join(copyErr, out.Close()), dst)
}
