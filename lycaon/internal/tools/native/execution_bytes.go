package native

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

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
type ExecutionBytes struct {
	Path     string
	Bytes    []byte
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
	content, revision, release, err := e.captureBytes(ctx, tctx, resolved, maxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return ExecutionBytes{}, sourceview.PathNotFound("read", resolved.DisplayPath, resolved.Abs)
	}
	if err != nil {
		return ExecutionBytes{}, err
	}
	if err := e.recordRead(ctx, tctx, resolved, revision.DiskSHA256, revision.ContentBytes, content); err != nil {
		release()
		return ExecutionBytes{}, err
	}
	return ExecutionBytes{Path: resolved.DisplayPath, Bytes: content, Revision: revision, release: release}, nil
}

func (e ExecutionRevisions) captureBytes(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, maxBytes int64) ([]byte, toolcontract.ExecutionRevision, func(), error) {
	root, rel := revisionLocation(resolved)
	revision := toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Mode: toolcontract.PublishedDiskRevision, Basis: toolcontract.CapturedRevision, RootID: root, Path: rel, Representation: toolcontract.OriginalEncodedBytes}
	if err := tools.ObserveCommandFileRead(ctx, resolved.Root.ID, resolved.ScopeRel); err != nil {
		return nil, revision, nil, err
	}
	if content, document, release, ok, err := e.captureDocument(ctx, tctx, resolved, maxBytes); ok || err != nil {
		return content, document, release, err
	}
	content, release, err := e.readCapturedBytes(ctx, tctx, resolved, maxBytes)
	if err != nil {
		return nil, revision, nil, err
	}
	revision.DiskSHA256 = textfile.SHA256(content)
	revision.ContentSHA256, revision.ContentBytes = revision.DiskSHA256, int64(len(content))
	if err := revision.Validate(); err != nil {
		release()
		return nil, revision, nil, err
	}
	return content, revision, release, nil
}

// recaptureBytes reads a literal pin's current state for Verify.
func (e ExecutionRevisions) recaptureBytes(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (toolcontract.ExecutionRevision, error) {
	stream, err := e.OpenStream(ctx, tctx, resolved.Abs, 0)
	if err != nil {
		return toolcontract.ExecutionRevision{}, err
	}
	return stream.Revision, stream.Reader.Close()
}

// PinOpened identifies the published bytes of a file another owner has just
// opened, hashing through the held descriptor without moving its offset, so
// the pin names exactly the object that owner reads.
func (e ExecutionRevisions) PinOpened(ctx context.Context, resolved projectpaths.Resolved, file *os.File) (toolcontract.ExecutionRevision, bool, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return toolcontract.ExecutionRevision{}, false, err
	}
	captured, err := e.scanFile(ctx, resolved, file, info, false)
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	defer captured.Close()
	return captured.revision, true, nil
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
// records that the chat read it.
func (e ExecutionRevisions) OpenNamedStream(ctx context.Context, tctx tools.ToolContext, path string, maxBytes int64) (ExecutionStream, error) {
	resolved, err := projectpaths.ResolveRead(ctx, e.Boundary, tctx, path)
	if err != nil {
		return ExecutionStream{}, err
	}
	stream, err := e.OpenWalkedStream(ctx, tctx, resolved, nil, maxBytes)
	if err != nil {
		return ExecutionStream{}, err
	}
	if err := e.RecordRead(ctx, tctx, resolved, stream); err != nil {
		_ = stream.Reader.Close()
		return ExecutionStream{}, err
	}
	return stream, nil
}

// RecordRead records that the chat read stream. A search that opened a file
// nobody named calls it before the first record it selects.
func (e ExecutionRevisions) RecordRead(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, stream ExecutionStream) error {
	return e.recordRead(ctx, tctx, resolved, stream.Revision.DiskSHA256, stream.Revision.ContentBytes, nil)
}

// recordRead places a file a command reads in the chat's locations and, when
// it holds credentials, in what the chat has been exposed to. Its bytes reach
// no output until both are recorded. A streamed credential file is captured
// here, because the caller holds no whole content.
func (e ExecutionRevisions) recordRead(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, sha256 string, size int64, content []byte) error {
	sourceview.RecordOutsideRead(ctx, tctx, resolved, sha256, size)
	if tctx.Effects.CredentialFiles == nil {
		return nil
	}
	if _, credential := tctx.CredentialPath(resolved.Abs); !credential {
		return nil
	}
	if content == nil {
		captured, _, release, err := e.captureBytes(ctx, tctx, resolved, sourceview.AccessCommand.MaxBytes())
		if err != nil {
			return fmt.Errorf("record credential file read: %w", err)
		}
		defer release()
		content = captured
	}
	if err := tctx.ObserveCredentialDelivery(ctx, resolved.Abs, resolved.DisplayPath, string(content)); err != nil {
		return fmt.Errorf("record credential file read: %w", err)
	}
	return nil
}

// OpenWalkedStream pins published disk bytes for an already-resolved path,
// reusing root when non-nil to avoid re-opening the root directory per file.
func (e ExecutionRevisions) OpenWalkedStream(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, root *fseffect.ReadRoot, maxBytes int64) (ExecutionStream, error) {
	return e.openWalkedStream(ctx, tctx, resolved, nil, maxBytes, func() (*os.File, error) {
		if root != nil {
			return root.Open(resolved.EffectLocation().Rel)
		}
		return fseffect.OpenRead(resolved.EffectLocation())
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
	if err := tools.ObserveCommandFileRead(ctx, resolved.Root.ID, resolved.ScopeRel); err != nil {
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
	content, revision, release, err := e.captureBytes(ctx, tctx, resolved, maxBytes)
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
