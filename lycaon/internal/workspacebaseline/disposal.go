package workspacebaseline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// ProvenFile identifies a recorded file within one selected root.
type ProvenFile struct {
	RootID, Rel string
	Mode        os.FileMode
	Body        string
}

// DisposalProof names sealed evidence. A landed overlay may have been
// applied only in part, so the project must account for those files.
type DisposalProof struct {
	Baseline, Overlay string
	Landed            bool
	Checkpoint        map[ProvenFile]bool
}

// VerifyDisposal checks surviving files before giving up a baseline-backed
// folder. A sealed result proves only the bytes it actually recorded.
func VerifyDisposal(ctx context.Context, roots []projectroot.RootRef, branch string, proof DisposalProof) error {
	var baseline *Reader
	var err error
	if proof.Baseline != "" {
		baseline, err = Open(ctx, proof.Baseline, ContentStore(proof.Baseline))
		if err != nil {
			return err
		}
		defer func() { _ = baseline.Close() }()
	}
	var overlay *Reader
	if proof.Overlay != "" {
		overlay, err = Open(ctx, proof.Overlay, ContentStore(proof.Overlay))
		if err != nil {
			return err
		}
		defer func() { _ = overlay.Close() }()
	}
	held, err := fseffect.OpenReadRoot(branch)
	if err != nil {
		return err
	}
	defer func() { _ = held.Close() }()
	buffer := make([]byte, 128<<10)
	return EntireBranch(roots, branch)(ctx, func(file CaptureFile) error {
		if fseffect.FinderMetadata(file.Info.Name(), file.Info.Mode().IsRegular()) {
			return nil
		}
		if file.RootID == "" {
			return fmt.Errorf("unmapped worker file %q", file.Path)
		}
		rel, err := filepath.Rel(branch, file.Abs)
		if err != nil {
			return err
		}
		body, err := disposalIdentity(ctx, held, rel, file.Info, true, false, buffer)
		if err != nil {
			return err
		}
		if proof.Checkpoint[ProvenFile{RootID: file.RootID, Rel: file.ScopeRel, Mode: file.Info.Mode(), Body: body}] {
			return nil
		}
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
		current, err := disposalIdentity(ctx, source, file.ScopeRel, file.Info, false, legacy, buffer)
		if err != nil {
			return err
		}
		if current != body {
			return fmt.Errorf("unaccounted worker file %q", file.Path)
		}
		return nil
	})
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
