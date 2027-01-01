package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// ExecutionRevisions captures and rechecks native program inputs and destinations.
type ExecutionRevisions struct {
	Boundary *sandbox.Boundary
	Literals *sourcecatalog.LiteralSearch
	// Memory belongs to the invoking program; non-program metadata checks hold no retained captures.
	Memory *toolcontract.ProgramMemory
}

// ExecutionSource is one pinned native input: the exact text the utility
// transforms and the revision a later publication rechecks.
type ExecutionSource struct {
	Path     string
	Content  string
	Encoding string
	Revision toolcontract.ExecutionRevision
	release  func()
}

// ExecutionRevisionConflict stops publication against a changed revision.
type ExecutionRevisionConflict struct {
	rejectOnce sync.Once
	reject     *toolrejection.ToolReject
	Path       string
	Pinned     toolcontract.ExecutionRevision
	Current    toolcontract.ExecutionRevision
	Cause      error
}

func (c *ExecutionRevisionConflict) Error() string {
	return fmt.Sprintf("program %s %s changed since it was captured", c.Pinned.Role, c.Path)
}

func (c *ExecutionRevisionConflict) Unwrap() []error {
	c.rejectOnce.Do(func() {
		data := map[string]any{"path": c.Path}
		if expected, observed := c.Pinned.Identity(), c.Current.Identity(); expected != "" && observed != "" && expected != observed {
			data["expected_revision"], data["observed_revision"] = expected, observed
		}
		c.reject = &toolrejection.ToolReject{Code: policycode.CommandRevisionConflict, Data: data}
	})
	if c.Cause == nil {
		return []error{c.reject}
	}
	return []error{c.reject, c.Cause}
}

// CaptureSource pins one native input from published disk before the transform
// that reads it.
func (e ExecutionRevisions) CaptureSource(ctx context.Context, tctx tools.ToolContext, path string) (ExecutionSource, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return ExecutionSource{}, err
	}
	maximum := sourceview.AccessCommand.MaxBytes()
	raw, _, revision, release, err := e.captureBytes(ctx, tctx, resolved, maximum)
	if errors.Is(err, fs.ErrNotExist) {
		return ExecutionSource{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
	}
	if err != nil {
		return ExecutionSource{}, err
	}
	return e.decodeSource(ctx, tctx, resolved, raw, revision, release)
}

func decodeWork(encoding string, raw int) int64 {
	if encoding == textfile.UTF8 || encoding == textfile.UTF8BOM {
		return int64(raw) + (64 << 10)
	}
	return 4*int64(raw) + (64 << 10)
}

func (e ExecutionRevisions) decodeSource(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, raw []byte, revision toolcontract.ExecutionRevision, release func()) (ExecutionSource, error) {
	maximum := sourceview.AccessCommand.MaxBytes()
	defer release()
	detection := textfile.Classify(raw)
	scratch, err := e.reserveWorking(ctx, decodeWork(detection.Encoding, len(raw)))
	if err != nil {
		return ExecutionSource{}, err
	}
	defer scratch()
	content, detection, err := textfile.Decode(raw, textfile.LimitsForRaw(maximum))
	if err != nil {
		return ExecutionSource{}, &toolrejection.ToolReject{Code: policycode.ReadBinaryDenied, Data: map[string]any{"path": resolved.DisplayPath, "bytes": len(raw), "reason": err.Error()}}
	}
	// Working covers the decoded representation while the surviving string
	// transfers to State; the raw capture lease is no longer needed.
	release()
	retainedBytes := int64(len(content))
	if detection.Encoding == textfile.UTF8BOM {
		retainedBytes += 3
	}
	retained, err := e.reserveCapture(ctx, retainedBytes)
	if err != nil {
		return ExecutionSource{}, err
	}
	revision.Representation = toolcontract.UTF8SourceBytes
	revision.ContentSHA256, revision.ContentBytes = textfile.StringSHA256(content), int64(len(content))
	if err = revision.Validate(); err != nil {
		retained()
		return ExecutionSource{}, err
	}
	sourceview.RecordOutsideRead(ctx, tctx, resolved, revision.DiskSHA256, int64(len(raw)))
	return ExecutionSource{Path: resolved.DisplayPath, Content: content, Encoding: detection.Encoding, Revision: revision, release: retained}, nil
}

// CaptureDestination pins a destination's revision, or its absence, before
// the program prepares the bytes it will publish there.
func (e ExecutionRevisions) CaptureDestination(ctx context.Context, tctx tools.ToolContext, path string) (toolcontract.ExecutionRevision, error) {
	resolved, err := projectpaths.ResolveWrite(ctx, e.Boundary, tctx, path)
	if err != nil {
		return toolcontract.ExecutionRevision{}, err
	}
	_, revision, err := captureDestinationRevision(ctx, tctx, resolved)
	return revision, err
}

// EndsInsideLine reports that the destination's last line has no line feed, so
// text added to it continues that line. Content the host did not load counts.
func (e ExecutionRevisions) EndsInsideLine(ctx context.Context, tctx tools.ToolContext, path string, pin toolcontract.ExecutionRevision) (bool, error) {
	resolved, err := projectpaths.ResolveWrite(ctx, e.Boundary, tctx, path)
	if err != nil {
		return false, err
	}
	st, current, err := captureDestinationRevision(ctx, tctx, resolved)
	if err != nil {
		return false, err
	}
	if !current.Same(pin) {
		return false, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: pin, Current: current}
	}
	if st.Disk == nil && st.Editor == nil {
		return current.Mode != toolcontract.AbsentRevision, nil
	}
	return st.Content != "" && !strings.HasSuffix(st.Content, "\n"), nil
}

// DeclareLaunchInput records the published bytes an external process may read
// at launch. It states disk provenance, not an observation of what it read.
func (e ExecutionRevisions) DeclareLaunchInput(ctx context.Context, tctx tools.ToolContext, path string) (toolcontract.ExecutionRevision, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return toolcontract.ExecutionRevision{}, err
	}
	f, err := resolved.OpenRead(ctx, tctx, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return toolcontract.ExecutionRevision{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
		}
		return toolcontract.ExecutionRevision{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return toolcontract.ExecutionRevision{}, err
	}
	if !info.Mode().IsRegular() {
		return toolcontract.ExecutionRevision{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return toolcontract.ExecutionRevision{}, err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	root, rel := revisionLocation(resolved)
	return toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Mode: toolcontract.PublishedDiskRevision, Basis: toolcontract.DeclaredAtLaunch,
		RootID: root, Path: rel, DiskSHA256: digest, Representation: toolcontract.OriginalEncodedBytes, ContentSHA256: digest, ContentBytes: size}, nil
}

// Verify recaptures each pin and conflicts on the first that moved. It is the
// only freshness check a pinned operation gets: there is no automatic retry.
func (e ExecutionRevisions) Verify(ctx context.Context, tctx tools.ToolContext, pins ...toolcontract.ExecutionRevision) error {
	for _, pin := range pins {
		abs, ok := pinnedAbs(tctx, pin)
		if !ok {
			return &ExecutionRevisionConflict{Path: pin.Path, Pinned: pin}
		}
		resolve := projectpaths.ResolveRead
		if pin.Role == toolcontract.DestinationRevision {
			resolve = projectpaths.ResolveWrite
		}
		resolved, err := resolve(ctx, e.Boundary, tctx, abs)
		if err != nil {
			return err
		}
		var current toolcontract.ExecutionRevision
		if pin.Basis == toolcontract.CapturedRevision && pin.Representation == toolcontract.OriginalEncodedBytes {
			var linked bool
			if pin.Role == toolcontract.DestinationRevision && resolved.Root.Path != "" {
				current, linked, err = linkRevision(resolved, toolcontract.ExecutionRevision{Role: pin.Role, Basis: pin.Basis, RootID: pin.RootID, Path: pin.Path})
			}
			if err == nil && !linked {
				current, err = e.recaptureBytes(ctx, tctx, resolved)
			}
		} else if pin.Role == toolcontract.SourceRevision {
			current, err = e.recaptureSource(ctx, tctx, resolved)
		} else {
			_, current, err = captureDestinationRevision(ctx, tctx, resolved)
		}
		var changed *ExecutionRevisionConflict
		if errors.As(err, &changed) {
			return changed
		}
		if errors.Is(err, fs.ErrNotExist) || toolrejection.AsToolReject(err) != nil {
			return &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: pin, Cause: err}
		}
		if err != nil {
			return err
		}
		if !current.Same(pin) {
			return &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: pin, Current: current}
		}
	}
	return nil
}

func rejectReadOnlyDestination(resolved projectpaths.Resolved) error {
	if info, err := os.Lstat(resolved.Abs); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o200 == 0 {
		refused := &projectpaths.PathError{Code: policycode.CommandOperandInvalid, Operand: resolved.DisplayPath, Reason: projectpaths.OperandReadOnlyFile}
		return errors.Join(refused, toolrejection.RejectInvalidArguments(refused.Code, refused.Facts()))
	}
	return nil
}

func captureDestinationRevision(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (sourceview.Text, toolcontract.ExecutionRevision, error) {
	st, revision, _, err := captureDestination(ctx, tctx, resolved)
	return st, revision, err
}

// captureDestination captures a destination with, for unsaved text, the file
// its save writes.
func captureDestination(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (sourceview.Text, toolcontract.ExecutionRevision, []byte, error) {
	if err := rejectReadOnlyDestination(resolved); err != nil {
		return sourceview.Text{}, toolcontract.ExecutionRevision{}, nil, err
	}
	root, rel := revisionLocation(resolved)
	revision := toolcontract.ExecutionRevision{Role: toolcontract.DestinationRevision, Basis: toolcontract.CapturedRevision, RootID: root, Path: rel}
	if resolved.Root.Path != "" {
		if link, linked, err := linkRevision(resolved, revision); err != nil || linked {
			return sourceview.Text{}, link, nil, err
		}
	}
	st, draft, err := sourceview.LoadPinnedDestination(ctx, tctx, resolved)
	if rawDestination(err) {
		st, revision, err := captureRawRevision(resolved, revision)
		return st, revision, nil, err
	}
	if os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist) {
		revision.Mode = toolcontract.AbsentRevision
		return sourceview.Text{}, revision, nil, nil
	}
	if err != nil {
		return sourceview.Text{}, toolcontract.ExecutionRevision{}, nil, err
	}
	if st.Editor != nil && st.Editor.Diverged {
		return sourceview.Text{}, toolcontract.ExecutionRevision{}, nil, divergedConflict(resolved, revision, st.Editor)
	}
	revision = textDestinationRevision(resolved, st, true)
	if st.Editor != nil {
		// Retaining the anchor lets later typing merge with the edit.
		if documents, _, ok := sourceview.DocumentsFor(tctx, resolved); ok {
			if err := documents.RetainRevision(ctx, tctx.Identity.ProjectID, st.Editor.ID, st.Editor.Revision); err != nil {
				return sourceview.Text{}, toolcontract.ExecutionRevision{}, nil, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: revision, Cause: err}
			}
		}
	}
	return st, revision, draft, revision.Validate()
}

func textDestinationRevision(resolved projectpaths.Resolved, st sourceview.Text, exists bool) toolcontract.ExecutionRevision {
	root, path := revisionLocation(resolved)
	revision := toolcontract.ExecutionRevision{Role: toolcontract.DestinationRevision, Basis: toolcontract.CapturedRevision, RootID: root, Path: path}
	if !exists {
		revision.Mode = toolcontract.AbsentRevision
		return revision
	}
	revision.ContentSHA256, revision.ContentBytes = textfile.StringSHA256(st.Content), int64(len(st.Content))
	if st.Editor != nil {
		revision.Mode, revision.Representation = toolcontract.AcceptedDocumentRevision, toolcontract.LogicalUTF8LF
		revision.DocumentID, revision.DocumentRevision, revision.DiskSHA256 = st.Editor.ID, st.Editor.Revision, st.Editor.BaseSHA256
	} else {
		revision.Mode, revision.Representation = toolcontract.PublishedDiskRevision, toolcontract.UTF8SourceBytes
		revision.DiskSHA256 = st.Disk.RawSHA256()
	}
	return revision
}

// CaptureResolvedLinkRevision reports whether resolved is a symbolic link and,
// when it is, returns the validated pinned revision of the link entry itself
// (its target string) using linkRevision without following the symlink target.
func CaptureResolvedLinkRevision(resolved projectpaths.Resolved) (toolcontract.ExecutionRevision, bool, error) {
	root, rel := revisionLocation(resolved)
	base := toolcontract.ExecutionRevision{
		Role:   toolcontract.SourceRevision,
		Basis:  toolcontract.CapturedRevision,
		RootID: root,
		Path:   rel,
	}
	if resolved.Root.Path != "" {
		return linkRevision(resolved, base)
	}
	info, err := os.Lstat(resolved.Abs)
	if errors.Is(err, os.ErrNotExist) {
		return toolcontract.ExecutionRevision{}, false, nil
	}
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return toolcontract.ExecutionRevision{}, false, nil
	}
	target, err := os.Readlink(resolved.Abs)
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	digest := textfile.SHA256([]byte(target))
	base.Mode, base.Representation = toolcontract.PublishedDiskRevision, toolcontract.OriginalEncodedBytes
	base.DiskSHA256, base.ContentSHA256, base.ContentBytes = digest, digest, int64(len(target))
	return base, true, base.Validate()
}

func linkRevision(resolved projectpaths.Resolved, revision toolcontract.ExecutionRevision) (toolcontract.ExecutionRevision, bool, error) {
	root, err := os.OpenRoot(resolved.Root.Path)
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(filepath.FromSlash(resolved.ScopeRel))
	if errors.Is(err, os.ErrNotExist) {
		return toolcontract.ExecutionRevision{}, false, nil
	}
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return toolcontract.ExecutionRevision{}, false, nil
	}
	target, err := root.Readlink(filepath.FromSlash(resolved.ScopeRel))
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	digest := textfile.SHA256([]byte(target))
	revision.Mode, revision.Representation = toolcontract.PublishedDiskRevision, toolcontract.OriginalEncodedBytes
	revision.DiskSHA256, revision.ContentSHA256, revision.ContentBytes = digest, digest, int64(len(target))
	return revision, true, revision.Validate()
}

// revisionLocation names a path by its attached root, or absolutely when it
// was granted outside every root.
func revisionLocation(resolved projectpaths.Resolved) (string, string) {
	if resolved.External || resolved.Root.ID == "" {
		return "", resolved.Abs
	}
	return resolved.Root.ID, resolved.ScopeRel
}

func pinnedAbs(tctx tools.ToolContext, pin toolcontract.ExecutionRevision) (string, bool) {
	if pin.RootID == "" {
		return pin.Path, filepath.IsAbs(pin.Path)
	}
	if pin.RootID == projectroot.WorkerBranchRootID && tctx.Source.WorkerBranchRoot != "" {
		return filepath.Join(tctx.Source.WorkerBranchRoot, filepath.FromSlash(pin.Path)), true
	}
	for _, root := range tctx.Source.Roots {
		if root.ID == pin.RootID {
			return filepath.Join(root.Path, filepath.FromSlash(pin.Path)), true
		}
	}
	return "", false
}

// sameLocation reports whether a resolved path is the one a pin captured.
func sameLocation(resolved projectpaths.Resolved, pin toolcontract.ExecutionRevision) bool {
	root, rel := revisionLocation(resolved)
	return root == pin.RootID && rel == pin.Path
}

// rawDestination reports a destination that has no editable text view: binary
// bytes or a file above the text door. Its revision is its exact disk bytes.
func rawDestination(err error) bool {
	reject := toolrejection.AsToolReject(err)
	return reject != nil && (reject.Code == policycode.ReadBinaryDenied || reject.Code == policycode.EditFileTooLarge)
}

func captureRawRevision(resolved projectpaths.Resolved, revision toolcontract.ExecutionRevision) (sourceview.Text, toolcontract.ExecutionRevision, error) {
	f, err := fseffect.OpenRead(resolved.EffectLocation())
	if err != nil {
		return sourceview.Text{}, toolcontract.ExecutionRevision{}, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return sourceview.Text{}, toolcontract.ExecutionRevision{}, err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	revision.Mode, revision.Representation = toolcontract.PublishedDiskRevision, toolcontract.OriginalEncodedBytes
	revision.DiskSHA256, revision.ContentSHA256, revision.ContentBytes = digest, digest, size
	return sourceview.Text{}, revision, revision.Validate()
}

// captureDestinationBytes captures a destination for an exact write and
// returns its current raw bytes, which an append stages ahead of the output.
func (e ExecutionRevisions) captureDestinationBytes(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, appendExisting bool) (sourceview.Text, toolcontract.ExecutionRevision, []byte, func(), error) {
	st, revision, draft, err := captureDestination(ctx, tctx, resolved)
	empty := func() {}
	if err != nil || !appendExisting || revision.Mode == toolcontract.AbsentRevision || (st.Editor == nil && st.Disk == nil) {
		return st, revision, nil, empty, err
	}
	if doc := st.Editor; doc != nil && !doc.IsItsFile {
		release, err := e.reserveWorking(ctx, 4*int64(len(doc.Text)))
		if err != nil {
			return st, revision, nil, empty, err
		}
		return st, revision, draft, release, nil
	}
	raw, _, release, err := e.readCapturedBytes(ctx, tctx, resolved, sourceview.AccessCommand.MaxBytes())
	if err != nil {
		return st, revision, nil, empty, err
	}
	if textfile.SHA256(raw) != revision.DiskSHA256 {
		release()
		return st, revision, nil, empty, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: revision}
	}
	return st, revision, raw, release, nil
}

func (s *ExecutionSource) Close() {
	if s.release != nil {
		s.release()
		s.release = nil
	}
	s.Content = ""
}
