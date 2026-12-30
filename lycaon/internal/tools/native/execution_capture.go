package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// Program captures use their existing aggregate accounts. Standalone host
// revision checks retain the same bounded reader without a program lifetime.
func (e ExecutionRevisions) reserveCapture(ctx context.Context, n int64) (func(), error) {
	if e.Memory == nil {
		return func() {}, ctx.Err()
	}
	return e.Memory.ReserveProgramState(ctx, n)
}
func (e ExecutionRevisions) reserveWorking(ctx context.Context, n int64) (func(), error) {
	if e.Memory == nil {
		return func() {}, ctx.Err()
	}
	return e.Memory.Reserve(ctx, n)
}

// readCapturedBytes owns whole-input capacity before allocation and preserves
// one descriptor, decoder and capture lifetime for every command caller.
func (e ExecutionRevisions) readCapturedBytes(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, maximum int64) (data []byte, release func(), finalErr error) {
	if maximum <= 0 {
		return nil, nil, fmt.Errorf("whole input capture requires a positive bound")
	}
	file, err := projectpaths.OpenSessionFile(ctx, tc, resolved, nil)
	if err != nil {
		return nil, nil, err
	}
	return e.readOpenedBytes(ctx, tc, resolved, file, maximum)
}

// DiskReadProof records the file observation taken before and after reading
// an open file descriptor, along with whether the file's change floor settled.
type DiskReadProof struct {
	Observation fspath.FileObservation
	Settled     bool
	Stable      bool
}

type diskReadObserverKey struct{}

// WithDiskReadObserver attaches a callback that receives the file-change proof
// recorded on the open file descriptor during a disk read.
func WithDiskReadObserver(ctx context.Context, fn func(DiskReadProof)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, diskReadObserverKey{}, fn)
}

func diskReadObserverFromContext(ctx context.Context) func(DiskReadProof) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(diskReadObserverKey{}).(func(DiskReadProof))
	return fn
}

// readOpenedBytes takes ownership of the checked descriptor, including
// close failures, budget reservation and the content observation.
func (e ExecutionRevisions) readOpenedBytes(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, file *os.File, maximum int64) (data []byte, release func(), finalErr error) {
	return e.readOpenedWith(ctx, tc, resolved, file, maximum, func(reader io.Reader) ([]byte, func(), error) {
		return e.readWholeInput(ctx, reader, maximum, resolved.DisplayPath)
	})
}

func (e ExecutionRevisions) readOpenedWith(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, file *os.File, maximum int64, readBytes func(io.Reader) ([]byte, func(), error)) (data []byte, release func(), finalErr error) {
	if err := e.admitOpenedRead(ctx, tc, resolved, file); err != nil {
		return nil, nil, err
	}
	var observation *sourcecatalog.ContentRead
	defer func() {
		defer observation.Close()
		if closeErr := file.Close(); closeErr != nil {
			if release != nil {
				release()
				data, release = nil, nil
			}
			if finalErr == nil {
				finalErr = closeErr
			} else {
				finalErr = errors.Join(finalErr, closeErr)
			}
		}
		if finalErr == nil {
			observation.Commit()
		}
	}()
	floor := fspath.FileChangeFloor(file)
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, &toolrejection.ToolReject{Code: policycode.ReadIsDirectory, Data: map[string]any{"path": resolved.DisplayPath}}
	}
	if !resolved.Compressed && info.Size() > maximum {
		return nil, nil, sourceview.AccessCommand.SizeReject("read", resolved.DisplayPath, info.Size(), maximum)
	}
	obsBefore := fspath.ObserveFile(info)
	var reader io.Reader = file
	if resolved.Compressed {
		releaseDecoder, err := e.reserveWorking(ctx, zstdcodec.StreamReaderMemoryReservation)
		if err != nil {
			return nil, nil, err
		}
		defer releaseDecoder()
		decoder, err := zstdcodec.NewStreamDecoder(file)
		if err != nil {
			return nil, nil, err
		}
		defer decoder.Close()
		reader = decoder
	}
	observation = e.observeFile(resolved, nil, info)
	data, release, finalErr = readBytes(observation.Wrap(ctx, reader))
	if finalErr != nil {
		return nil, nil, finalErr
	}
	if observer := diskReadObserverFromContext(ctx); observer != nil {
		afterInfo, afterErr := file.Stat()
		var obsAfter fspath.FileObservation
		if afterErr == nil {
			obsAfter = fspath.ObserveFile(afterInfo)
		}
		stable := !resolved.Compressed && afterErr == nil && obsBefore.Known && obsAfter == obsBefore
		observer(DiskReadProof{
			Observation: obsBefore,
			Settled:     stable && floor.Settles(obsBefore),
			Stable:      stable,
		})
	}
	return data, release, nil
}

// BufferedBytes owns one admitted whole operand or staged result. It carries
// no source identity; CaptureBytes and OpenStream own file pins.
type BufferedBytes struct {
	Bytes   []byte
	buffer  captureBuffer
	limitID string
	closed  bool
}

// NewBufferedBytes uses the capture owner's existing capacity admission for a
// genuinely buffered result. Every growth includes old/new capacity overlap.
func (e ExecutionRevisions) NewBufferedBytes(ctx context.Context, maximum int64, limitID string) (*BufferedBytes, error) {
	if maximum <= 0 || limitID == "" {
		return nil, fmt.Errorf("buffered bytes require a positive named limit")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &BufferedBytes{buffer: captureBuffer{revisions: e, ctx: ctx, maximum: maximum}, limitID: limitID}, nil
}

func (b *BufferedBytes) Write(p []byte) (int, error) {
	if b.closed {
		return 0, io.ErrClosedPipe
	}
	if err := b.buffer.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > b.buffer.maximum-int64(len(b.Bytes)) {
		return 0, tools.CommandLimitExceeded(b.limitID, b.buffer.maximum, int64(len(b.Bytes))+int64(len(p)))
	}
	if err := b.buffer.Append(p); err != nil {
		return 0, err
	}
	b.Bytes = b.buffer.bytes
	return len(p), nil
}

// Reset starts another record in the same admitted backing capacity. Existing
// byte views must be discarded before calling it; the lease survives until Close.
func (b *BufferedBytes) Reset() error {
	if b.closed {
		return io.ErrClosedPipe
	}
	if err := b.buffer.ctx.Err(); err != nil {
		return err
	}
	b.buffer.bytes = b.buffer.bytes[:0]
	b.Bytes = b.buffer.bytes
	return nil
}

func (b *BufferedBytes) Close() {
	if !b.closed {
		b.closed = true
		b.buffer.Close()
		b.Bytes = nil
	}
}

// ReadWholeInput gathers a genuinely buffered operand using the same capacity
// owner as file capture. Admission precedes allocation and growth overlap.
func (e ExecutionRevisions) ReadWholeInput(ctx context.Context, reader io.Reader, maximum int64) (*BufferedBytes, error) {
	return e.readBufferedBytes(ctx, reader, maximum)
}

func (e ExecutionRevisions) readBufferedBytes(ctx context.Context, reader io.Reader, maximum int64) (*BufferedBytes, error) {
	buffer, err := e.NewBufferedBytes(ctx, maximum, "whole_file_bytes")
	if err != nil {
		return nil, err
	}
	release, err := e.reserveWorking(ctx, 32<<10)
	if err != nil {
		buffer.Close()
		return nil, err
	}
	defer release()
	var chunk [32 << 10]byte
	readLimit := maximum
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	_, err = io.CopyBuffer(buffer, io.LimitReader(reader, readLimit), chunk[:])
	if err != nil {
		buffer.Close()
		return nil, err
	}
	return buffer, nil
}

func (e ExecutionRevisions) readWholeInput(ctx context.Context, reader io.Reader, maximum int64, displayPath string) ([]byte, func(), error) {
	buffer, err := e.readBufferedBytes(ctx, reader, maximum)
	if err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.CommandLimitExceeded {
			reject.Data["path"] = displayPath
		}
		return nil, nil, err
	}
	return buffer.Bytes, buffer.Close, nil
}

type captureBuffer struct {
	revisions ExecutionRevisions
	ctx       context.Context
	bytes     []byte
	maximum   int64
	release   func()
}

func (b *captureBuffer) Append(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	limit := min(b.maximum, int64(math.MaxInt))
	if limit <= 0 || int64(len(p)) > limit-int64(len(b.bytes)) {
		return fmt.Errorf("capture buffer exceeds %d-byte limit", b.maximum)
	}
	wanted := int64(len(b.bytes)) + int64(len(p))
	if wanted > int64(cap(b.bytes)) {
		doubled := int64(cap(b.bytes))
		if doubled <= limit/2 {
			doubled *= 2
		} else {
			doubled = limit
		}
		floor := int64(64)
		if cap(b.bytes) > 0 {
			floor = max(int64(64<<10), doubled)
		}
		capacity := min(limit, max(wanted, floor))
		reserved := min(limit, max(wanted, max(int64(64<<10), doubled)))
		release, err := b.revisions.reserveCapture(b.ctx, reserved)
		if err != nil {
			return err
		}
		bytes := make([]byte, len(b.bytes), int(capacity))
		copy(bytes, b.bytes)
		if b.release != nil {
			b.release()
		}
		b.bytes, b.release = bytes, release
	}
	b.bytes = append(b.bytes, p...)
	return nil
}
func (b *captureBuffer) Close() {
	if b.release != nil {
		b.release()
		b.release = nil
	}
	b.bytes = nil
}

// InventorySources binds a held read session to exactly one root. The survey
// owner has pinned its draft inventory separately. Rechecking editor state
// here would mix a later generation into the published disk snapshot.
func (e ExecutionRevisions) InventorySources(tc tools.ToolContext, rootID string) (func(context.Context, string) (string, func(), error), func()) {
	reads := projectpaths.NewReadSession(e.Boundary, tc)
	return func(ctx context.Context, path string) (string, func(), error) {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		resolved, err := reads.ResolveChecked(ctx, path)
		if err != nil {
			return "", nil, err
		}
		if resolved.External || rootID == "" || resolved.Root.ID != rootID || resolved.Abs != path {
			return "", nil, fs.ErrPermission
		}
		file, err := reads.Open(ctx, resolved)
		if err != nil {
			return "", nil, err
		}
		raw, release, err := e.readOpenedBytes(ctx, tc, resolved, file, sourceview.AccessCommand.MaxBytes())
		if err != nil {
			return "", nil, err
		}
		revision, err := publishedSourceRevision(resolved, raw)
		if err != nil {
			release()
			return "", nil, err
		}
		source, err := e.decodeSource(ctx, tc, resolved, raw, revision, release)
		if err != nil {
			return "", nil, err
		}
		return source.Content, source.Close, nil
	}, reads.Close
}
