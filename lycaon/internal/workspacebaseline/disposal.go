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

// VerifyDisposal checks surviving files before giving up a baseline-backed
// folder. A sealed result proves only the bytes it actually recorded.
// A landing may have applied just part of it, so the overlay alone cannot
// stand in for the project in that case.
func VerifyDisposal(ctx context.Context, roots []projectroot.RootRef, branch, baselinePath, discardedOverlay string, proven map[ProvenFile]bool) error {
	var baseline *Reader
	var err error
	if baselinePath != "" {
		baseline, err = Open(ctx, baselinePath, ContentStore(baselinePath))
		if err != nil {
			return err
		}
		defer func() { _ = baseline.Close() }()
	}
	var overlay *Reader
	if discardedOverlay != "" {
		overlay, err = Open(ctx, discardedOverlay, ContentStore(discardedOverlay))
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
	return Branch(roots, branch)(ctx, func(file CaptureFile) error {
		rel, err := filepath.Rel(branch, file.Abs)
		if err != nil {
			return err
		}
		body, err := disposalIdentity(ctx, held, rel, file.Info, true, buffer)
		if err != nil {
			return err
		}
		if proven[ProvenFile{RootID: file.RootID, Rel: file.ScopeRel, Mode: file.Info.Mode(), Body: body}] {
			return nil
		}
		for _, record := range []*Reader{baseline, overlay} {
			if record == nil {
				continue
			}
			entry, ok, err := record.LookupIdentity(ctx, roots, file.RootID, file.ScopeRel)
			if err != nil {
				return err
			}
			if ok && !entry.Deleted && entry.Mode == uint32(file.Info.Mode()) &&
				(entry.SHA256 == body && file.Info.Mode().IsRegular() || entry.LinkTarget == body && file.Info.Mode()&os.ModeSymlink != 0) {
				return nil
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
		current, err := disposalIdentity(ctx, source, file.ScopeRel, file.Info, false, buffer)
		if err != nil {
			return err
		}
		if current != body {
			return fmt.Errorf("unaccounted worker file %q", file.Path)
		}
		return nil
	})
}

func disposalIdentity(ctx context.Context, root *fseffect.ReadRoot, rel string, expected os.FileInfo, sameEntry bool, buffer []byte) (string, error) {
	if expected.Mode()&os.ModeSymlink != 0 {
		return root.Readlink(rel, nil)
	}
	if !expected.Mode().IsRegular() {
		return "", fmt.Errorf("unsupported worker file %q", rel)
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
	if expected.Mode() != before.Mode() || sameEntry && !os.SameFile(expected, before) {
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
