package native

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// ExecutionStream is one pinned input opened for streaming without loading the
// entire file into memory when backed by an uncompressed regular file on disk.
type ExecutionStream struct {
	Path            string
	Reader          io.ReadCloser
	Revision        toolcontract.ExecutionRevision
	FirstNullOffset int
	ContentLearned  bool
}

// ExecutionBytes is one pinned literal input: the exact stream bytes a native
// byte utility consumes and the revision naming them. Binary content is data.
// ModTime is the open file's modification time for disk inputs, or the capture
// time (time.Now) for unsaved editor text not yet written to disk.
type ExecutionBytes struct {
	Path     string
	Bytes    []byte
	ModTime  time.Time
	Revision toolcontract.ExecutionRevision
	release  func()
}

// CaptureBytes pins one literal byte input before the utility reads it. Unsaved
// text the person has open is encoded as a save would write it; otherwise the
// published file bytes are captured. Inputs above maxBytes refuse with
// READ_FILE_TOO_LARGE before materialization; nothing is truncated.
func (e ExecutionRevisions) CaptureBytes(ctx context.Context, tctx tools.ToolContext, path string, maxBytes int64) (ExecutionBytes, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return ExecutionBytes{}, err
	}
	content, modTime, revision, release, err := e.captureBytes(ctx, tctx, resolved, maxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return ExecutionBytes{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
	}
	if err != nil {
		return ExecutionBytes{}, err
	}
	return ExecutionBytes{Path: resolved.DisplayPath, Bytes: content, ModTime: modTime, Revision: revision, release: release}, nil
}

func (e ExecutionRevisions) captureBytes(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, maxBytes int64) ([]byte, time.Time, toolcontract.ExecutionRevision, func(), error) {
	root, rel := revisionLocation(resolved)
	revision := toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Mode: toolcontract.PublishedDiskRevision, Basis: toolcontract.CapturedRevision, RootID: root, Path: rel, Representation: toolcontract.OriginalEncodedBytes}
	if err := projectpaths.AdmitAskedRead(tctx, resolved.Abs); err != nil {
		return nil, time.Time{}, revision, nil, err
	}
	if err := tools.ObserveCommandFileRead(ctx, resolved.Abs); err != nil {
		return nil, time.Time{}, revision, nil, err
	}
	if content, document, release, ok, err := e.captureDocument(ctx, tctx, resolved, maxBytes); ok || err != nil {
		return content, time.Now(), document, release, err
	}
	content, modTime, release, err := e.readCapturedBytes(ctx, tctx, resolved, maxBytes)
	if err != nil {
		return nil, time.Time{}, revision, nil, err
	}
	revision, err = publishedSourceRevision(resolved, content)
	if err != nil {
		release()
		return nil, time.Time{}, revision, nil, err
	}
	return content, modTime, revision, release, nil
}

func publishedSourceRevision(resolved projectpaths.Resolved, content []byte) (toolcontract.ExecutionRevision, error) {
	root, rel := revisionLocation(resolved)
	digest := textfile.SHA256(content)
	revision := toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Mode: toolcontract.PublishedDiskRevision, Basis: toolcontract.CapturedRevision, RootID: root, Path: rel, Representation: toolcontract.OriginalEncodedBytes, DiskSHA256: digest, ContentSHA256: digest, ContentBytes: int64(len(content))}
	return revision, revision.Validate()
}

// recaptureBytes reads a literal pin's current state for Verify.
func (e ExecutionRevisions) recaptureBytes(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (toolcontract.ExecutionRevision, error) {
	stream, err := e.OpenStream(ctx, tctx, resolved.Abs, 0)
	if err != nil {
		return toolcontract.ExecutionRevision{}, err
	}
	return stream.Revision, stream.Reader.Close()
}

// OpenStream pins published disk bytes before streaming. Credential inputs
// use the bounded capture owner; regular and compressed inputs verify captured
// block hashes before delivering bytes.
func (e ExecutionRevisions) OpenStream(ctx context.Context, tctx tools.ToolContext, path string, maxBytes int64) (ExecutionStream, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return ExecutionStream{}, err
	}
	return e.OpenWalkedStream(ctx, tctx, resolved, nil, maxBytes)
}

// OpenNamedStream opens a file the agent named, as OpenStream does, and
// records the read when the file lies outside the attached folders.
func (e ExecutionRevisions) OpenNamedStream(ctx context.Context, tctx tools.ToolContext, path string, maxBytes int64) (ExecutionStream, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return ExecutionStream{}, err
	}
	stream, err := e.OpenWalkedStream(ctx, tctx, resolved, nil, maxBytes)
	if err == nil {
		sourceview.RecordOutsideRead(ctx, tctx, resolved, stream.Revision.DiskSHA256, stream.Revision.ContentBytes)
	}
	return stream, err
}

// OpenNamedDevice opens a character device that the agent named. It may have no
// end, so nothing is captured and no revision names its bytes. It reports false
// for any other kind of file.
func (e ExecutionRevisions) OpenNamedDevice(ctx context.Context, tctx tools.ToolContext, path string) (io.ReadCloser, bool, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return nil, false, err
	}
	if info, err := os.Stat(resolved.Abs); err != nil || info.Mode()&fs.ModeCharDevice == 0 {
		return nil, false, nil //nolint:nilerr // the ordinary open reports what is wrong with the path
	}
	if err := projectpaths.AdmitRuledRead(tctx, resolved.Abs); err != nil {
		return nil, false, err
	}
	if err := tools.ObserveCommandFileRead(ctx, resolved.Abs); err != nil {
		return nil, false, err
	}
	file, err := projectpaths.OpenSessionFile(ctx, tctx, resolved, nil)
	if err != nil {
		return nil, false, err
	}
	if err := e.admitOpenedRead(ctx, tctx, resolved, file); err != nil {
		return nil, false, err
	}
	// Another file may have taken the place of the device.
	if info, err := file.Stat(); err != nil || info.Mode()&fs.ModeCharDevice == 0 {
		return nil, false, errors.Join(err, file.Close())
	}
	return file, true, nil
}

// OpenWalkedStream pins published disk bytes for an already-resolved path,
// reusing root when non-nil to avoid re-opening the root directory per file.
func (e ExecutionRevisions) OpenWalkedStream(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, root *fseffect.ReadRoot, maxBytes int64) (ExecutionStream, error) {
	return e.openWalkedStream(ctx, tctx, resolved, nil, maxBytes, func() (*os.File, error) {
		return resolved.OpenRead(ctx, tctx, root)
	})
}

// OpenBoundWalkedStream opens bound through root when present and records literal filter observations when eligible.
func (e ExecutionRevisions) OpenBoundWalkedStream(ctx context.Context, tctx tools.ToolContext, bound projectpaths.BoundPath, root *fseffect.ReadRoot, catalog *CatalogObservation, maxBytes int64) (ExecutionStream, error) {
	return e.openWalkedStream(ctx, tctx, bound.Resolved, catalog, maxBytes, func() (*os.File, error) {
		return bound.OpenWithRoot(root)
	})
}

func isProtectedStreamPath(tctx tools.ToolContext, resolved projectpaths.Resolved, catalog *CatalogObservation) bool {
	classified := resolved.Abs
	if _, rel, ok := tctx.SourceLocation(resolved.Abs); ok {
		classified = rel
	}
	if protectedpath.IsCredentialFile(classified) {
		return true
	}
	if resolved.ScopeRel != "" && protectedpath.IsCredentialFile(resolved.ScopeRel) {
		return true
	}
	return catalog != nil && catalog.Rel != "" && protectedpath.IsCredentialFile(catalog.Rel)
}

func (e ExecutionRevisions) openWalkedStream(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, catalog *CatalogObservation, maxBytes int64, openFile func() (*os.File, error)) (ExecutionStream, error) {
	if err := projectpaths.AdmitAskedRead(tctx, resolved.Abs); err != nil {
		return ExecutionStream{}, err
	}
	if err := tools.ObserveCommandFileRead(ctx, resolved.Abs); err != nil {
		return ExecutionStream{}, err
	}
	if tctx.Effects.CredentialFiles != nil && isProtectedStreamPath(tctx, resolved, catalog) {
		return e.captureStream(ctx, tctx, resolved, maxBytes)
	}
	if unsaved, err := sourceview.HoldsUnsavedText(ctx, tctx, resolved); err != nil || unsaved {
		if err != nil {
			return ExecutionStream{}, err
		}
		return e.captureStream(ctx, tctx, resolved, maxBytes)
	}
	if resolved.Compressed {
		return e.openCompressedStream(ctx, tctx, resolved)
	}
	file, err := openFile()
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist) {
			return ExecutionStream{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
		}
		return ExecutionStream{}, err
	}
	if err := e.admitOpenedRead(ctx, tctx, resolved, file); err != nil {
		return ExecutionStream{}, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return ExecutionStream{}, err
	}
	if info.IsDir() {
		_ = file.Close()
		return ExecutionStream{}, &toolrejection.ToolReject{Code: policycode.ReadIsDirectory, Data: map[string]any{"path": resolved.DisplayPath}}
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return e.captureStream(ctx, tctx, resolved, maxBytes)
	}
	return e.openRegularStream(ctx, resolved, catalog, file, info, maxBytes)
}

func (e ExecutionRevisions) admitOpenedRead(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, file *os.File) error {
	if e.Boundary == nil || resolved.External {
		return nil
	}
	if err := e.Boundary.AssertReachedReadScope(ctx, resolved.Root.Path, resolved.ScopeRel, file.Name(), tc.ProfileID()); err != nil {
		return projectpaths.PathOperationError(resolved.DisplayPath, errors.Join(err, file.Close()))
	}
	return nil
}

// OpenReviewedNativeStream opens an exact protected entry through its retained
// stage permit. Its bytes keep the ordinary verifier and output admission.
func (e ExecutionRevisions) OpenReviewedNativeStream(ctx context.Context, tc tools.ToolContext, path string, maxBytes int64) (ExecutionStream, bool, error) {
	identity := tc.NativeControlPlaneReadIdentity()
	if !identity.NativeRead {
		return ExecutionStream{}, false, nil
	}
	path = tc.ExactControlPlaneReadPath(ctx, path)
	if path == "" {
		return ExecutionStream{}, false, nil
	}
	for _, permit := range tc.Files.ControlPlanePermits {
		if permit.NativeReadPath(identity) != path {
			continue
		}
		if err := ctx.Err(); err != nil {
			return ExecutionStream{}, true, err
		}
		in := tools.ActionConfineInputsForContext(tc, nil)
		scope := confine.ControlPlaneAccessScope{
			Roots: in.Roots, View: in.View, SessionScratch: in.SessionScratchRoot, SessionOutput: in.SessionOutputRoot,
		}
		resolved := projectpaths.Resolved{Abs: path, DisplayPath: path, External: true}
		if tc.Effects.CredentialFiles != nil && isProtectedStreamPath(tc, resolved, nil) {
			return ExecutionStream{}, true, &toolrejection.ToolReject{Code: policycode.SandboxControlPlaneDenied, Data: map[string]any{"path": path, "mode": "read"}}
		}
		file, err := permit.OpenNativeRead(identity, path, scope)
		if err != nil {
			return ExecutionStream{}, true, err
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return ExecutionStream{}, true, err
		}
		stream, err := e.openRegularStream(ctx, resolved, nil, file, info, maxBytes)
		return stream, true, err
	}
	return ExecutionStream{}, false, nil
}

func (e ExecutionRevisions) openRegularStream(ctx context.Context, resolved projectpaths.Resolved, catalog *CatalogObservation, file *os.File, info os.FileInfo, maxBytes int64) (ExecutionStream, error) {
	if maxBytes > 0 && info.Size() > maxBytes {
		_ = file.Close()
		return ExecutionStream{}, sourceview.AccessRead.SizeReject("read", resolved.DisplayPath, info.Size(), maxBytes)
	}
	captured, err := e.scanFileAt(ctx, resolved, catalog, file, info, true)
	if err != nil {
		_ = file.Close()
		return ExecutionStream{}, err
	}
	return ExecutionStream{
		Path:            resolved.DisplayPath,
		Reader:          &verifiedSeekReader{verifiedSource: captured, file: file},
		Revision:        captured.revision,
		FirstNullOffset: captured.firstNull,
		ContentLearned:  captured.learned,
	}, nil
}

func (e ExecutionRevisions) captureStream(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, maxBytes int64) (ExecutionStream, error) {
	if maxBytes <= 0 {
		maxBytes = sourceview.AccessCommand.MaxBytes()
	}
	content, _, revision, release, err := e.captureBytes(ctx, tctx, resolved, maxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return ExecutionStream{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
	}
	if err != nil {
		return ExecutionStream{}, err
	}
	return ExecutionStream{
		Path:            resolved.DisplayPath,
		Reader:          &captureReadCloser{reader: bytes.NewReader(content), release: release},
		Revision:        revision,
		FirstNullOffset: bytes.IndexByte(content, 0),
	}, nil
}

func (b *ExecutionBytes) Close() {
	if b.release != nil {
		b.release()
		b.release = nil
	}
	b.Bytes = nil
}

type captureReadCloser struct {
	reader  io.Reader
	release func()
}

func (r *captureReadCloser) Read(p []byte) (int, error) {
	if r.reader == nil {
		return 0, io.ErrClosedPipe
	}
	return r.reader.Read(p)
}

func (r *captureReadCloser) Close() error {
	r.reader = nil
	if r.release != nil {
		r.release()
		r.release = nil
	}
	return nil
}
