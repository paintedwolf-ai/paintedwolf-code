package workspacebaseline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// DisposalProof names sealed evidence. A landed overlay may have been
// applied only in part, so the project must account for those files.
type DisposalProof struct {
	Baseline, Overlay string
	Landed            bool
	ProjectFiles      map[layeredfs.QualifiedPath]bool
	Repositories      map[string]string
}

// VerifyDisposal checks surviving files before giving up a baseline-backed
// folder. A sealed result proves only the bytes it actually recorded.
func VerifyDisposal(ctx context.Context, roots []projectroot.RootRef, branch string, proof DisposalProof) (string, error) {
	var baseline *Reader
	var err error
	if proof.Baseline != "" {
		baseline, err = Open(ctx, proof.Baseline, ContentStore(proof.Baseline))
		if err != nil {
			return "", err
		}
		defer func() { _ = baseline.Close() }()
	}
	var overlay *Reader
	if proof.Overlay != "" {
		overlay, err = Open(ctx, proof.Overlay, ContentStore(proof.Overlay))
		if err != nil {
			return "", err
		}
		defer func() { _ = overlay.Close() }()
	}
	files := proof.ProjectFiles
	if files == nil {
		files = make(map[layeredfs.QualifiedPath]bool)
	}
	for _, record := range []*Reader{baseline, overlay} {
		if record == nil {
			continue
		}
		if err := record.EachIdentity(ctx, roots, func(e Entry) error {
			name := layeredfs.QualifiedPath{RootID: e.RootID, Rel: e.ScopeRel}
			if e.File.Deleted || os.FileMode(e.File.Mode).IsDir() {
				delete(files, name)
			} else {
				files[name] = true
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	digest, err := folderDigest(ctx, roots, branch, proof.Repositories, func(file CaptureFile, body string, buffer []byte) error {
		name := layeredfs.QualifiedPath{RootID: file.RootID, Rel: file.ScopeRel}
		// The adapter checked all copy entries except Git storage.
		if proof.ProjectFiles != nil && !files[name] && !strings.Contains("/"+file.ScopeRel+"/", "/.git/") {
			return nil
		}
		delete(files, name)
		newFile, sealed := false, false
		for _, record := range []*Reader{baseline, overlay} {
			if record == nil {
				continue
			}
			entry, ok, err := record.LookupIdentity(ctx, roots, file.RootID, file.ScopeRel)
			if err != nil {
				return err
			}
			if record == baseline {
				newFile = !ok
			}
			if ok && !entry.Deleted && entry.Mode == uint32(file.Info.Mode()) &&
				(entry.SHA256 == body && file.Info.Mode().IsRegular() || entry.LinkTarget == body && file.Info.Mode()&os.ModeSymlink != 0) {
				if record == baseline || !proof.Landed {
					return nil
				}
				sealed = true
			}
		}
		project, err := projectroot.ActiveRoot(roots, file.RootID)
		if err != nil {
			return err
		}
		source, err := fseffect.OpenReadRoot(project.Path)
		if err != nil {
			return err
		}
		defer func() { _ = source.Close() }()
		// Released byte landings created new regular files with mode 0600.
		legacy := newFile && sealed && file.Info.Mode()&^os.FileMode(0o666) == 0
		if proof.ProjectFiles != nil {
			info, err := source.Stat(file.ScopeRel, false, nil)
			if err != nil {
				return err
			}
			if !info.Mode.IsRegular() || info.Mode != file.Info.Mode() {
				return fmt.Errorf("different project file %q", file.Path)
			}
		}
		current, err := disposalIdentity(ctx, source, file.ScopeRel, file.Info, false, legacy, buffer)
		if err != nil {
			return err
		}
		if current != body {
			return fmt.Errorf("unaccounted worker file %q", file.Path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	for name := range files {
		return "", fmt.Errorf("missing worker file %q", projectroot.BaselineDisplayPath(roots, name.RootID, name.Rel))
	}
	return digest, nil
}

// ReleasedDigest reads the same physical files after the database has let
// go of the last holder. Only a digest from a completed check may match it.
func ReleasedDigest(ctx context.Context, branch string, repositories map[string]string) (digest string, empty bool, err error) {
	digest, err = folderDigest(ctx, nil, branch, repositories, nil)
	return digest, err == nil && digest == fmt.Sprintf("%x", sha256.Sum256(nil)), err
}

func folderDigest(ctx context.Context, roots []projectroot.RootRef, branch string, repositories map[string]string, check func(CaptureFile, string, []byte) error) (string, error) {
	held, err := fseffect.OpenReadRoot(branch)
	if err != nil {
		return "", err
	}
	defer func() { _ = held.Close() }()
	buffer := make([]byte, 128<<10)
	var leaves []string
	for path, state := range repositories {
		leaves = append(leaves, fmt.Sprintf("%q git %q\n", path, state))
	}
	err = EntireBranch(roots, branch)(ctx, func(file CaptureFile) error {
		if check != nil {
			if file.RootID == "" || strings.TrimSpace(file.ScopeRel) != file.ScopeRel {
				return fmt.Errorf("unmapped worker entry %q", file.Path)
			}
			if file.Info.Name() == ".git" && repositories[file.Path] == "" {
				return fmt.Errorf("unregistered worker repository %q", file.Path)
			}
		}
		if fseffect.FinderMetadata(file.Info.Name(), file.Info.Mode().IsRegular()) {
			return nil
		}
		if file.Info.Mode().IsRegular() && repositoryEntry(file.Path, repositories) {
			return nil
		}
		meta, err := adapter.CopyMetadata(file.Abs, file.Info)
		if err != nil {
			return err
		}
		if file.Info.IsDir() {
			leaves = append(leaves, fmt.Sprintf("%q dir %o %x\n", file.Path, file.Info.Mode(), meta))
			return nil
		}
		rel, err := filepath.Rel(branch, file.Abs)
		if err != nil {
			return err
		}
		body, err := disposalIdentity(ctx, held, rel, file.Info, true, false, buffer)
		if err != nil {
			return err
		}
		if check != nil {
			if err := check(file, body, buffer); err != nil {
				return fmt.Errorf("worker file %q: %w", file.Path, err)
			}
		}
		leaves = append(leaves, fmt.Sprintf("%q %o %q %x\n", file.Path, file.Info.Mode(), body, meta))
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.Sort(leaves)
	h := sha256.New()
	for _, leaf := range leaves {
		_, _ = h.Write([]byte(leaf))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func disposalIdentity(ctx context.Context, root *fseffect.ReadRoot, rel string, expected os.FileInfo, sameEntry, legacy bool, buffer []byte) (string, error) {
	if expected.Mode()&os.ModeSymlink != 0 {
		return root.Readlink(rel, nil)
	}
	if !expected.Mode().IsRegular() {
		return "", fmt.Errorf("unsupported worker file %q", rel)
	}
	entry, err := root.Stat(rel, false, nil)
	if err != nil {
		return "", err
	}
	if !entry.Mode.IsRegular() {
		return "", sourceblob.ErrFileChanged
	}
	file, _, err := root.OpenCanonicalFile(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	before, err := file.Stat()
	if err != nil {
		return "", err
	}
	modeMatches := expected.Mode() == before.Mode() || legacy && before.Mode() == 0o600
	if !modeMatches || sameEntry && !os.SameFile(expected, before) {
		return "", fmt.Errorf("%w at %q (mode %v vs %v, same entry required %t)", sourceblob.ErrFileChanged, rel, expected.Mode(), before.Mode(), sameEntry)
	}
	digest, err := digestFile(ctx, file, buffer)
	if err != nil {
		return "", err
	}
	after, err := file.Stat()
	if err != nil {
		return "", err
	}
	if before.Size() != after.Size() || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		return "", sourceblob.ErrFileChanged
	}
	return digest, nil
}

// Only recorded repositories have a semantic proof. Arbitrary files,
// including hooks and info/exclude, still require their own evidence.
func repositoryEntry(path string, repositories map[string]string) bool {
	if len(repositories) == 0 {
		return false
	}
	dir, rel, ok := strings.Cut(path, ".git/")
	if !ok || repositories[dir+".git"] == "" {
		return false
	}
	switch rel {
	case "HEAD", "packed-refs", "config", "index", "COMMIT_EDITMSG", "objects/info/alternates":
		return true
	}
	if strings.HasPrefix(rel, "refs/") || strings.HasPrefix(rel, "logs/") {
		return true
	}
	if id, ok := strings.CutPrefix(rel, "sharedindex."); ok {
		return gitObjectID(id)
	}
	if name, ok := strings.CutPrefix(rel, "objects/pack/pack-"); ok {
		id, suffix, _ := strings.Cut(name, ".")
		return gitObjectID(id) && (suffix == "pack" || suffix == "idx" || suffix == "rev")
	}
	if name, ok := strings.CutPrefix(rel, "objects/"); ok {
		shard, id, ok := strings.Cut(name, "/")
		return ok && len(shard) == 2 && gitObjectID(shard+id)
	}
	return false
}

func gitObjectID(id string) bool {
	if len(id) != 40 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}
