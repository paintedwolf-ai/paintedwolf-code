package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/textfile"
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
func (e ExecutionRevisions) readCapturedBytes(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, maximum int64) (data []byte, modTime time.Time, release func(), finalErr error) {
	if maximum <= 0 {
		return nil, time.Time{}, nil, fmt.Errorf("whole input capture requires a positive bound")
	}
	file, err := resolved.OpenRead(ctx, tc, nil)
	if err != nil {
		return nil, time.Time{}, nil, err
	}
	return e.readOpenedBytes(ctx, tc, resolved, file, maximum)
}

func (e ExecutionRevisions) admitOpenedStat(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, file *os.File) (fs.FileInfo, error) {
	if err := e.admitOpenedRead(ctx, tc, resolved, file); err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if info.IsDir() {
		_ = file.Close()
		return nil, &toolrejection.ToolReject{Code: policycode.ReadIsDirectory, Data: map[string]any{"path": resolved.DisplayPath}}
	}
	return info, nil
}

// readOpenedBytes takes ownership of the checked descriptor, including
// close failures, budget reservation and the content observation.
func (e ExecutionRevisions) readOpenedBytes(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, file *os.File, maximum int64) ([]byte, time.Time, func(), error) {
	info, err := e.admitOpenedStat(ctx, tc, resolved, file)
	if err != nil {
		return nil, time.Time{}, nil, err
	}
	data, release, err := e.readAdmittedBytes(ctx, resolved, file, info, maximum, nil)
	if err != nil {
		return nil, time.Time{}, nil, err
	}
	return data, info.ModTime(), release, nil
}

func (e ExecutionRevisions) readAdmittedBytes(ctx context.Context, resolved projectpaths.Resolved, file *os.File, info fs.FileInfo, maximum int64, proof *inventoryProof) (data []byte, release func(), finalErr error) {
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
	if !resolved.Compressed && info.Size() > maximum {
		return nil, nil, sourceview.AccessCommand.SizeReject("read", resolved.DisplayPath, info.Size(), maximum)
	}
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
	data, release, finalErr = e.readWholeInput(ctx, observation.Wrap(ctx, reader), maximum, resolved.DisplayPath)
	if finalErr != nil {
		return nil, nil, finalErr
	}
	if proof != nil {
		proof.finish(file)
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

const copyChunk = 32 << 10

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
	release, err := e.reserveWorking(ctx, copyChunk)
	if err != nil {
		buffer.Close()
		return nil, err
	}
	defer release()
	var chunk [copyChunk]byte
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
func (e ExecutionRevisions) InventorySources(tc tools.ToolContext, rootID string, maxBytes, headerBytes int64) sourceview.InventoryReads {
	reads := projectpaths.NewReadSession(e.Boundary, tc)
	open := func(ctx context.Context, path string) (projectpaths.Resolved, *os.File, error) {
		if err := ctx.Err(); err != nil {
			return projectpaths.Resolved{}, nil, err
		}
		resolved, err := reads.ResolveChecked(ctx, path)
		if err != nil {
			return projectpaths.Resolved{}, nil, err
		}
		if resolved.External || rootID == "" || resolved.Root.ID != rootID || resolved.Abs != path {
			return projectpaths.Resolved{}, nil, fs.ErrPermission
		}
		file, err := reads.Open(ctx, resolved)
		return resolved, file, err
	}
	return sourceview.InventoryReads{
		Capture: func(ctx context.Context, path string) (sourceview.InventoryCapture, error) {
			resolved, file, err := open(ctx, path)
			if err != nil {
				return sourceview.InventoryCapture{}, err
			}
			return e.captureInventoryFile(ctx, tc, resolved, file, maxBytes, headerBytes)
		},
		Head: func(ctx context.Context, path string, limit int) (head []byte, err error) {
			resolved, file, err := open(ctx, path)
			if err != nil {
				return nil, err
			}
			if _, err := e.admitOpenedStat(ctx, tc, resolved, file); err != nil {
				return nil, err
			}
			defer func() { err = errors.Join(err, file.Close()) }()
			return io.ReadAll(io.LimitReader(file, int64(limit)))
		},
		Close: reads.Close,
	}
}

// Only an unchanged descriptor on a settled filesystem can prove that a
// later lookup still names the bytes just read.
type inventoryProof struct {
	floor fspath.ChangeFloor
	seen  fspath.FileObservation
}

func (p *inventoryProof) finish(file *os.File) {
	after, err := file.Stat()
	if err != nil || !p.floor.Settles(p.seen) || fspath.ObserveFile(after) != p.seen {
		p.seen = fspath.FileObservation{}
	}
}

func (e ExecutionRevisions) captureInventoryFile(ctx context.Context, tc tools.ToolContext, resolved projectpaths.Resolved, file *os.File, maxBytes, headerBytes int64) (captured sourceview.InventoryCapture, err error) {
	floor := fspath.FileChangeFloor(file)
	info, err := e.admitOpenedStat(ctx, tc, resolved, file)
	if err != nil {
		return sourceview.InventoryCapture{}, err
	}
	proof := inventoryProof{floor: floor, seen: fspath.ObserveFile(info)}
	defer func() {
		if err == nil && !resolved.Compressed {
			captured.Seen = proof.seen
		}
	}()
	if !resolved.Compressed && maxBytes > 0 && info.Size() > maxBytes {
		return e.streamOversizedInventory(ctx, file, maxBytes, headerBytes, &proof)
	}
	raw, release, err := e.readAdmittedBytes(ctx, resolved, file, info, sourceview.AccessCommand.MaxBytes(), &proof)
	if err != nil {
		return sourceview.InventoryCapture{}, err
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return e.oversizedInventoryHeader(ctx, textfile.SHA256(raw), int64(len(raw)), copyChunk, raw[:min(len(raw), int(max(int64(0), headerBytes)))], release)
	}
	revision, err := publishedSourceRevision(resolved, raw)
	if err != nil {
		release()
		return sourceview.InventoryCapture{}, err
	}
	source, err := e.decodeSource(ctx, tc, resolved, raw, revision, release)
	if err != nil {
		return sourceview.InventoryCapture{}, err
	}
	work := decodeWork(source.Encoding, len(raw))
	if maxBytes > 0 && int64(len(source.Content)) > maxBytes {
		prefix := []byte(source.Content[:min(len(source.Content), int(max(int64(0), headerBytes)))])
		return e.oversizedInventoryHeader(ctx, textfile.StringSHA256(source.Content), int64(len(source.Content)), work, prefix, source.Close)
	}
	return sourceview.InventoryCapture{
		Text:  source.Content,
		Size:  int64(len(source.Content)),
		Work:  work,
		Close: source.Close,
	}, nil
}

func (e ExecutionRevisions) oversizedInventoryHeader(ctx context.Context, digest string, size, work int64, prefix []byte, releaseFull func()) (sourceview.InventoryCapture, error) {
	header := append([]byte(nil), prefix...)
	releaseFull()
	releaseHeader, err := e.reserveCapture(ctx, int64(len(header)))
	if err != nil {
		return sourceview.InventoryCapture{}, err
	}
	return sourceview.InventoryCapture{
		Header:    header,
		Digest:    digest,
		Size:      size,
		Oversized: true,
		Work:      work,
		Close:     releaseHeader,
	}, nil
}

func (e ExecutionRevisions) streamOversizedInventory(ctx context.Context, file *os.File, maxBytes, headerBytes int64, proof *inventoryProof) (captured sourceview.InventoryCapture, finalErr error) {
	var releaseHeader func()
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			finalErr = errors.Join(finalErr, closeErr)
		}
		if finalErr != nil && releaseHeader != nil {
			releaseHeader()
			captured = sourceview.InventoryCapture{}
		}
	}()
	working, err := e.reserveWorking(ctx, copyChunk)
	if err != nil {
		return sourceview.InventoryCapture{}, err
	}
	defer working()
	headerCap := max(int64(0), headerBytes)
	releaseHeader, err = e.reserveCapture(ctx, headerCap)
	if err != nil {
		return sourceview.InventoryCapture{}, err
	}
	header := make([]byte, 0, headerCap)
	h := sha256.New()
	var chunk [copyChunk]byte
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return sourceview.InventoryCapture{}, err
		}
		n, readErr := file.Read(chunk[:])
		if n > 0 {
			_, _ = h.Write(chunk[:n])
			total += int64(n)
			if rem := int(headerCap) - len(header); rem > 0 {
				header = append(header, chunk[:min(n, rem)]...)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return sourceview.InventoryCapture{}, readErr
		}
	}
	proof.finish(file)
	if total <= maxBytes {
		return sourceview.InventoryCapture{}, io.ErrUnexpectedEOF
	}
	return sourceview.InventoryCapture{
		Header:    header,
		Digest:    hex.EncodeToString(h.Sum(nil)),
		Size:      total,
		Oversized: true,
		Work:      copyChunk,
		Close:     releaseHeader,
	}, nil
}
