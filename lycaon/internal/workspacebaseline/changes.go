package workspacebaseline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/textfile"
)

// ChangeKind says how a path differs from its baseline.
type ChangeKind string

const (
	ChangeCreated  ChangeKind = "created"
	ChangeModified ChangeKind = "modified"
	ChangeDeleted  ChangeKind = "deleted"
)

// Change is one path the branch tree no longer holds as the baseline recorded it.
// RootID and ScopeRel identify the file; Path is its display spelling.
type Change struct {
	RootID   string
	ScopeRel string
	Path     string
	Kind     ChangeKind
	FileType os.FileMode // Mode type bits, from the baseline for a deletion.
}

// ChangeSet compares each entry with its baseline and sorts changes by display path.
func (r *Reader) ChangeSet(ctx context.Context, roots []projectroot.RootRef, branch string) ([]Change, error) {
	var changes []Change
	err := r.eachChange(ctx, roots, branch, func(change Change) error {
		changes = append(changes, change)
		if len(changes) > DefaultMaxOverlayFiles {
			return &OverlayBudgetExceededError{
				Files:    len(changes),
				MaxFiles: DefaultMaxOverlayFiles,
				Reason:   fmt.Sprintf("%d changed files exceeds limit of %d", len(changes), DefaultMaxOverlayFiles),
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Path != changes[j].Path {
			return changes[i].Path < changes[j].Path
		}
		if changes[i].RootID != changes[j].RootID {
			return changes[i].RootID < changes[j].RootID
		}
		return changes[i].ScopeRel < changes[j].ScopeRel
	})
	return changes, nil
}

// EachChange visits every path that differs from the manifest, whatever their number.
func (r *Reader) EachChange(ctx context.Context, roots []projectroot.RootRef, branch string, visit func(path string) error) error {
	return r.eachChange(ctx, roots, branch, func(change Change) error { return visit(change.Path) })
}

func (r *Reader) eachChange(ctx context.Context, roots []projectroot.RootRef, branch string, visit func(Change) error) error {
	tree := branchTree{branch: branch}
	defer tree.close()
	err := r.EachIdentity(ctx, roots, func(entry Entry) error {
		if sandbox.OmitWorkerPath(entry.ScopeRel) {
			return nil
		}
		base, rel, err := branchLocationAt(roots, branch, entry.RootID, entry.ScopeRel)
		if err != nil {
			return err
		}
		current, err := tree.lookup(filepath.Join(base, rel))
		if err != nil {
			return err
		}
		kind, mode, err := statChange(current, entry.File)
		if err != nil {
			return err
		}
		if kind != "" {
			if err := visit(Change{RootID: entry.RootID, ScopeRel: entry.ScopeRel, Path: projectroot.BaselineDisplayPath(roots, entry.RootID, entry.ScopeRel), Kind: kind, FileType: mode.Type()}); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	return Branch(roots, branch)(ctx, func(file CaptureFile) error {
		_, exists, err := r.LookupIdentity(ctx, roots, file.RootID, file.ScopeRel)
		if err != nil {
			return err
		}
		present, err := overlayContent(file.Info)
		if err != nil {
			return err
		}
		if !exists && present {
			return visit(Change{RootID: file.RootID, ScopeRel: file.ScopeRel, Path: file.Path, Kind: ChangeCreated, FileType: file.Info.Mode().Type()})
		}
		return nil
	})
}

// Folders have no body but can replace a recorded entry. Temporary
// nodes have neither a body nor a place in the published result.
func overlayContent(info os.FileInfo) (bool, error) {
	if info == nil {
		return false, nil
	}
	kind := layeredfs.KindFromMode(info.Mode())
	if kind == "" {
		return false, fmt.Errorf("unsupported file type for %s: %v", info.Name(), info.Mode())
	}
	return !info.IsDir() && !kind.IsSpecial(), nil
}

// Time selects which bodies need comparison. An unpinned body cannot prove equality.
func statChange(current branchEntry, before File) (ChangeKind, os.FileMode, error) {
	after := current.info
	if after != nil && after.IsDir() {
		return ChangeModified, after.Mode(), nil
	}
	present, err := overlayContent(after)
	if err != nil {
		return "", 0, err
	}
	if !present {
		return ChangeDeleted, os.FileMode(before.Mode), nil
	}
	mode := after.Mode()
	if mode != os.FileMode(before.Mode) || after.Size() != before.Size {
		return ChangeModified, mode, nil
	}
	if mode&os.ModeSymlink != 0 {
		target, err := current.parent.Readlink(current.name)
		if err != nil {
			return "", 0, err
		}
		if target != before.LinkTarget {
			return ChangeModified, mode, nil
		}
	} else if after.ModTime().UnixNano() != before.MtimeNano {
		equal, err := matchesBody(current, before)
		if err != nil {
			return "", 0, err
		}
		if !equal {
			return ChangeModified, mode, nil
		}
	}
	return "", 0, nil
}

// PathGone includes a parent that became a file, which reports ENOTDIR.
func PathGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// PathComparison is one path's change with the text of each side. Kind is empty
// when the path matches its baseline. A side with no text to compare, such as an
// oversized, binary or special file, leaves its Has flag false.
type PathComparison struct {
	Kind ChangeKind
	// Absent means neither the baseline nor the tree holds the path.
	Absent        bool
	Abs           string
	Before, After string
	HasBefore     bool
	HasAfter      bool
}

// ComparePath answers for one path without walking the tree.
func (r *Reader) ComparePath(ctx context.Context, roots []projectroot.RootRef, branch, path string) (PathComparison, error) {
	base, rel, err := branchLocation(roots, branch, path)
	if err != nil {
		return PathComparison{}, err
	}
	abs := filepath.Join(base, rel)
	out := PathComparison{Abs: abs}
	before, inBaseline, err := r.lookupPath(ctx, roots, path)
	if err != nil {
		return PathComparison{}, err
	}
	tree := branchTree{branch: branch}
	defer tree.close()
	current, err := tree.lookup(abs)
	if err != nil {
		return PathComparison{}, err
	}
	if inBaseline {
		out.Kind, _, err = statChange(current, before)
		if err != nil {
			return PathComparison{}, err
		}
	} else {
		out.Absent = current.info == nil
		present, err := overlayContent(current.info)
		if err != nil {
			return PathComparison{}, err
		}
		if present {
			out.Kind = ChangeCreated
		}
	}
	if out.Kind == "" {
		return out, nil
	}
	out.Before, out.HasBefore = r.baselineText(ctx, path, before, inBaseline)
	out.After, out.HasAfter = liveText(current, out.Kind)
	return out, nil
}

// baselineText treats a body it cannot decode as having no text to compare.
func (r *Reader) baselineText(ctx context.Context, path string, before File, inBaseline bool) (string, bool) {
	if !inBaseline {
		return "", true
	}
	if before.Opaque || before.SHA256 == "" {
		return "", false
	}
	text, _, err := r.content(ctx, path, before)
	if err != nil {
		return "", false
	}
	return text, true
}

// liveText reads a regular file. The open does not block, so a FIFO with no writer
// answers at once. A file it cannot read as text within the branch has no text to
// compare.
func liveText(current branchEntry, kind ChangeKind) (string, bool) {
	if kind == ChangeDeleted {
		return "", true
	}
	file, err := current.open()
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxContentBytes {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(file, MaxContentBytes+1))
	if err != nil || len(body) > MaxContentBytes {
		return "", false
	}
	doc, _, err := textfile.Open(body, textfile.LimitsForRaw(MaxContentBytes))
	if err != nil {
		return "", false
	}
	return doc.Text(), true
}

// PathMove is one manifest path and the path its content may have moved to.
type PathMove struct{ From, To string }

// MoveUnchanged reports whether the file now at To has the bytes the baseline holds
// at From. A body the baseline did not pin is no match.
func (r *Reader) MoveUnchanged(ctx context.Context, roots []projectroot.RootRef, branch string, move PathMove) (bool, error) {
	before, inBaseline, err := r.lookupPath(ctx, roots, move.From)
	if err != nil {
		return false, err
	}
	if !inBaseline || before.Deleted {
		return false, nil
	}
	base, rel, err := branchLocation(roots, branch, move.To)
	if err != nil {
		return false, err
	}
	tree := branchTree{branch: branch}
	defer tree.close()
	current, err := tree.lookup(filepath.Join(base, rel))
	if err != nil {
		return false, err
	}
	return matchesBody(current, before)
}

func matchesBody(current branchEntry, before File) (bool, error) {
	if current.info == nil || !current.info.Mode().IsRegular() {
		return false, nil
	}
	if before.Opaque || before.SHA256 == "" {
		return false, nil
	}
	file, err := current.open()
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != before.Size {
		return false, nil
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false, err
	}
	return hex.EncodeToString(hash.Sum(nil)) == before.SHA256, nil
}

// BranchPathAt locates a recorded file without interpreting its name as a root label.
func BranchPathAt(roots []projectroot.RootRef, branch, rootID, scopeRel string) (string, error) {
	base, rel, err := branchLocationAt(roots, branch, rootID, scopeRel)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, rel), nil
}

// BranchLocation is where one manifest path lives: its project root and the branch tree file.
type BranchLocation struct {
	RootID string
	Rel    string
	Abs    string
}

// LocateInBranch maps a manifest path onto its root and branch tree file.
func LocateInBranch(roots []projectroot.RootRef, branch, path string) (BranchLocation, error) {
	if len(roots) == 0 {
		return BranchLocation{}, fmt.Errorf("project roots required")
	}
	chosen, rel, err := manifestRoot(roots, path)
	if err != nil {
		return BranchLocation{}, err
	}
	base, treeRel, err := branchLocation(roots, branch, path)
	if err != nil {
		return BranchLocation{}, err
	}
	return BranchLocation{RootID: chosen.ID, Rel: rel, Abs: filepath.Join(base, treeRel)}, nil
}

// manifestRoot resolves a manifest path to its root and root-relative path. A multi-root manifest
// qualifies paths outside the primary root as @label/rel.
func manifestRoot(roots []projectroot.RootRef, path string) (projectroot.RootRef, string, error) {
	if len(roots) == 1 {
		return roots[0], filepath.ToSlash(filepath.Clean(path)), nil
	}
	primary, err := projectroot.PrimaryRoot(roots)
	if err != nil {
		return projectroot.RootRef{}, "", err
	}
	if !strings.HasPrefix(path, "@") {
		return primary, filepath.ToSlash(filepath.Clean(path)), nil
	}
	label, rel, ok := strings.Cut(path[1:], "/")
	if !ok {
		return projectroot.RootRef{}, "", fmt.Errorf("invalid qualified baseline path")
	}
	for _, root := range roots {
		if strings.EqualFold(root.Label, label) {
			return root, rel, nil
		}
	}
	return projectroot.RootRef{}, "", fmt.Errorf("unknown baseline root")
}

// branchLocationAt splits a structured identity into the tree holding it and
// its place there. Multi-root trees keep one directory per root under the
// branch; single-root trees keep the root's files at the branch top.
func branchLocationAt(roots []projectroot.RootRef, branch, rootID, scopeRel string) (base, rel string, err error) {
	if err := validateIdentity(rootID, scopeRel); err != nil {
		return "", "", err
	}
	if err := requireRoot(roots, rootID); err != nil {
		return "", "", err
	}
	base = branch
	if len(roots) > 1 {
		dir, err := projectroot.BranchDirForID(rootID)
		if err != nil {
			return "", "", err
		}
		base = filepath.Join(branch, dir)
	}
	if scopeRel == "" || filepath.IsAbs(scopeRel) || sandbox.HasParentTraversal(scopeRel) {
		return "", "", fmt.Errorf("invalid baseline path")
	}
	return base, filepath.FromSlash(scopeRel), nil
}

// branchLocation splits a manifest path into the tree holding it and its place there.
func branchLocation(roots []projectroot.RootRef, branch, path string) (base, rel string, err error) {
	base = branch
	if len(roots) > 1 {
		chosen, rootRel, err := manifestRoot(roots, path)
		if err != nil {
			return "", "", err
		}
		path = rootRel
		dir, err := projectroot.BranchDirForID(chosen.ID)
		if err != nil {
			return "", "", err
		}
		base = filepath.Join(branch, dir)
	}
	if path == "" || filepath.IsAbs(path) || sandbox.HasParentTraversal(path) {
		return "", "", fmt.Errorf("invalid baseline path")
	}
	return base, filepath.FromSlash(path), nil
}

// CanonicalPath maps a manifest path onto the project root it was captured
// from, the same way branchPath maps it onto the branch tree.
func CanonicalPath(roots []projectroot.RootRef, path string) (string, error) {
	if len(roots) == 0 {
		return "", fmt.Errorf("project roots required")
	}
	chosen, rel, err := manifestRoot(roots, path)
	if err != nil {
		return "", err
	}
	if rel == "" || filepath.IsAbs(rel) || sandbox.HasParentTraversal(rel) {
		return "", fmt.Errorf("invalid baseline path")
	}
	return filepath.Join(chosen.Path, filepath.FromSlash(rel)), nil
}

// OverlayChange is one path a sealed overlay records, against its baseline.
type OverlayChange struct {
	RootID     string
	Rel        string
	Final      File
	Base       File
	BaseExists bool
	// Body reads pinned content by digest.
	Body func(sha string) ([]byte, error)
}

// EachOverlayChange visits a sealed overlay's paths with their baseline state. It reads only the
// immutable manifests and their pinned content, never a working tree.
func EachOverlayChange(ctx context.Context, baselinePath, overlayPath string, roots []projectroot.RootRef, visit func(OverlayChange) error) error {
	if err := validateRoots(roots); err != nil {
		return err
	}
	blobs := ContentStore(baselinePath)
	baseline, err := Open(ctx, baselinePath, blobs)
	if err != nil {
		return err
	}
	defer func() { _ = baseline.Close() }()
	overlay, err := Open(ctx, overlayPath, blobs)
	if err != nil {
		return err
	}
	defer func() { _ = overlay.Close() }()
	body := func(sha string) ([]byte, error) {
		var content bytes.Buffer
		err := blobs.CopySHA(ctx, sha, &content)
		return content.Bytes(), err
	}
	return overlay.EachIdentity(ctx, roots, func(entry Entry) error {
		if err := requireRoot(roots, entry.RootID); err != nil {
			return err
		}
		base, exists, err := baseline.LookupIdentity(ctx, roots, entry.RootID, entry.ScopeRel)
		if err != nil {
			return err
		}
		if entry.File.Opaque && os.FileMode(entry.File.Mode).IsRegular() {
			return fmt.Errorf("overlay body for %s was not captured", entry.Path)
		}
		return visit(OverlayChange{RootID: entry.RootID, Rel: entry.ScopeRel, Final: entry.File, Base: base, BaseExists: exists, Body: body})
	})
}
