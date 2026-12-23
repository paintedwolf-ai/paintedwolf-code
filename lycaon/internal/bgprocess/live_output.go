package bgprocess

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

const (
	liveOutputCoalesceWindow = 40 * time.Millisecond
	liveOutputSchemaVersion  = 1

	// Bounded safe diagnostic codes written to status.json on finalization/retention failure.
	diagRetentionFailed    = "retention_failed"
	diagFinalizationFailed = "finalization_failed"
)

// LiveEndedFile carries one finalized screened file for durable retention.
type LiveEndedFile struct {
	Leaf           string
	Representation string // "text" or "json"
	Content        []byte
	SHA256         string
	Complete       bool
}

// LiveEndedRetention describes a finalized job or terminal view set to commit
// to the session output retention service before exposing ended status.json.
type LiveEndedRetention struct {
	SessionID string
	ProjectID string
	Subdir    string // scratch.JobOutputsSubdir or scratch.TerminalOutputsSubdir
	HostID    string
	ToolName  string
	ToolCall  string
	OutputDir string
	Files     []LiveEndedFile
}

// LiveFiles names the output files of one job or terminal.
type LiveFiles struct {
	SessionID string
	Subdir    string // scratch.JobOutputsSubdir or scratch.TerminalOutputsSubdir
	HostID    string
	OutputDir string
}

// LiveOutputSink connects bgprocess to the session @output directory and to
// the owner of the room in it.
type LiveOutputSink interface {
	SessionOutputDir(sessionID string) (string, bool)
	// ReserveLiveFiles grants up to want bytes for the files of a running job.
	ReserveLiveFiles(ctx context.Context, files LiveFiles, want int64) (int64, error)
	// SettleLiveFiles records the room those files need after a write.
	SettleLiveFiles(files LiveFiles, held int64)
	// RetainEndedFiles turns the reservation into retained final files.
	RetainEndedFiles(ctx context.Context, req LiveEndedRetention) error
	// EndLiveFiles keeps the files of a job that will not write final ones.
	EndLiveFiles(ctx context.Context, files LiveFiles, reason TerminationReason) error
}

// errNoOutputRoom reports that running jobs already use all the room they may.
var errNoOutputRoom = errors.New("no room for this job's output files")

// liveOutputState coordinates coalesced publication without ever inverting
// lock order with processTable.mu:
//   - closed / finalized are lock-free atomics used to fence writes after disposal.
//   - timerMu ONLY guards timer and dirty and is NEVER held while calling into
//     jobs.mu, publishMu, or pubMu.
//   - pubMu serializes publications per handle. stop() is called ONLY outside
//     jobs.mu and drains pubMu so no in-flight rename can complete after
//     disposal returns.
type liveOutputState struct {
	closed    atomic.Bool
	published atomic.Bool
	finalized atomic.Bool
	// updateFailed is true while live updates keep failing.
	updateFailed atomic.Bool

	timerMu sync.Mutex
	timer   *time.Timer
	dirty   bool

	pubMu      sync.Mutex
	generation uint64
	// onDisk holds the size of each data file written so far.
	onDisk map[string]int64
	// Package-internal test hooks for deterministic synchronization without sleeps.
	testBeforeWriteHook func()
	testOnStopWaitHook  func()
	testWriteFileHook   func(leaf string) error
}

func (s *liveOutputState) stop() {
	if s == nil {
		return
	}
	s.closed.Store(true)
	s.timerMu.Lock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.dirty = false
	s.timerMu.Unlock()
	if hook := s.testOnStopWaitHook; hook != nil {
		hook()
	}
	// Drain any in-flight publishLiveOutput outside jobs.mu so no rename can
	// outlive disposal.
	func() {
		s.pubMu.Lock()
		defer s.pubMu.Unlock()
	}()
}

// SetLiveOutputSink attaches the live output file sink for @output/jobs and
// @output/terminals publication.
func (r *Registry) SetLiveOutputSink(sink LiveOutputSink) {
	if r == nil {
		return
	}
	r.jobs.mu.Lock()
	r.Output.liveSink = sink
	r.jobs.mu.Unlock()
}

// releaseLiveFiles hands over the files of a job that left before its final
// files were retained. Callers have stopped its publication.
func (r *Output) releaseLiveFiles(proc *Process) {
	r.jobs.mu.Lock()
	sink := r.liveSink
	reason := proc.reason
	r.jobs.mu.Unlock()
	st := &proc.liveOut
	st.pubMu.Lock()
	unowned := len(st.onDisk) > 0 && !st.finalized.Load()
	st.pubMu.Unlock()
	if sink == nil || !unowned {
		return
	}
	outputDir, ok := sink.SessionOutputDir(proc.SessionID)
	if !ok {
		return
	}
	ctx := context.Background()
	if err := sink.EndLiveFiles(ctx, liveFilesOf(proc, outputDir), reason); err != nil {
		slog.WarnContext(ctx, "live output files not retained", "session_id", proc.SessionID, "handle", proc.Handle, "error", err)
	}
}

func liveFilesOf(proc *Process, outputDir string) LiveFiles {
	files := LiveFiles{SessionID: proc.SessionID, Subdir: scratch.JobOutputsSubdir, HostID: proc.Handle, OutputDir: outputDir}
	if proc.kind == processKindPTY {
		files.Subdir = scratch.TerminalOutputsSubdir
	}
	return files
}

func contentBytes(files []LiveEndedFile) int64 {
	var total int64
	for _, f := range files {
		total += int64(len(f.Content))
	}
	return total
}

// clipToRoom shortens files, smallest first, until they fit into room bytes.
func clipToRoom(files []LiveEndedFile, room int64) (capped bool) {
	bySize := make([]*LiveEndedFile, len(files))
	for i := range files {
		bySize[i] = &files[i]
	}
	slices.SortStableFunc(bySize, func(a, b *LiveEndedFile) int { return cmp.Compare(len(a.Content), len(b.Content)) })
	for i, f := range bySize {
		share := room / int64(len(bySize)-i)
		if int64(len(f.Content)) > share {
			clipSingleLeaf(f, int(share))
			capped = true
		}
		room -= int64(len(f.Content))
	}
	return capped
}

func clipSingleLeaf(f *LiveEndedFile, limit int) {
	if limit <= 0 {
		f.Content = nil
	} else if f.Leaf == "network.jsonl" {
		f.Content = cutTailJSONL(f.Content, limit)
	} else {
		f.Content = []byte(CutTail(string(f.Content), limit))
	}
	f.SHA256 = sha256Hex(f.Content)
	f.Complete = false
}

// OutputPathForHandle returns the stable @output/jobs/<host-id>/ or
// @output/terminals/<host-id>/ path for a registered session handle.
func (r *Registry) OutputPathForHandle(sessionID, handle string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.jobs.mu.Lock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	available := proc != nil && !proc.silent && !proc.discarded && proc.liveOut.published.Load() && !proc.liveOut.closed.Load()
	r.jobs.mu.Unlock()
	if !available {
		return "", false
	}
	rel, err := scratch.LiveOutputDirRel(liveFilesOf(proc, "").Subdir, proc.Handle)
	if err != nil {
		return "", false
	}
	return "@output/" + rel, true
}

func (r *Output) scheduleLiveOutput(ctx context.Context, proc *Process, immediate bool) {
	if r == nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	sink := r.liveSink
	silent := proc.silent
	discarded := proc.discarded
	r.jobs.mu.Unlock()
	if sink == nil || silent || discarded {
		return
	}
	if immediate {
		r.publishLiveUpdate(ctx, proc)
		return
	}
	st := &proc.liveOut
	if st.closed.Load() || st.finalized.Load() {
		return
	}
	st.timerMu.Lock()
	if st.closed.Load() || st.finalized.Load() {
		st.timerMu.Unlock()
		return
	}
	st.dirty = true
	if st.timer == nil {
		detached := context.WithoutCancel(ctx)
		st.timer = time.AfterFunc(liveOutputCoalesceWindow, func() {
			r.flushCoalescedLiveOutput(detached, proc)
		})
	}
	st.timerMu.Unlock()
}

func (r *Output) flushCoalescedLiveOutput(ctx context.Context, proc *Process) {
	st := &proc.liveOut
	st.timerMu.Lock()
	st.timer = nil
	if st.closed.Load() || st.finalized.Load() || !st.dirty {
		st.timerMu.Unlock()
		return
	}
	st.dirty = false
	st.timerMu.Unlock()
	r.publishLiveUpdate(ctx, proc)
}

// publishLiveUpdate reports the first failure of a run of failed updates; the
// next output or the job's end writes the files again.
func (r *Output) publishLiveUpdate(ctx context.Context, proc *Process) {
	err := r.publishLiveOutput(ctx, proc, false)
	if failedBefore := proc.liveOut.updateFailed.Swap(err != nil); err != nil && !failedBefore {
		slog.WarnContext(ctx, "live output update failed", "session_id", proc.SessionID, "handle", proc.Handle, "error", err)
	}
}

// finalizeLiveOutput synchronously writes the final screened data files,
// retains them durably through LiveOutputSink, and publishes ended status.json last.
func (r *Output) finalizeLiveOutput(ctx context.Context, proc *Process) error {
	if r == nil || proc == nil {
		return nil
	}
	r.jobs.mu.Lock()
	sink := r.liveSink
	silent := proc.silent
	r.jobs.mu.Unlock()
	if sink == nil || silent {
		return nil
	}
	err := r.publishLiveOutput(ctx, proc, true)
	if err != nil {
		slog.WarnContext(ctx, "live output finalization incomplete",
			"session_id", proc.SessionID,
			"handle", proc.Handle,
			"error", err,
		)
	}
	return err
}

func (r *Output) publishLiveOutput(ctx context.Context, proc *Process, finalize bool) error {
	r.jobs.mu.Lock()
	sink := r.liveSink
	r.jobs.mu.Unlock()
	if sink == nil {
		return nil
	}
	outputDir, ok := sink.SessionOutputDir(proc.SessionID)
	if !ok || strings.TrimSpace(outputDir) == "" {
		return nil
	}

	st := &proc.liveOut
	st.pubMu.Lock()
	defer st.pubMu.Unlock()
	if st.closed.Load() || (st.finalized.Load() && !finalize) {
		return nil
	}
	if finalize {
		st.timerMu.Lock()
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.dirty = false
		st.timerMu.Unlock()
	}

	// Screen the full retained window so secrets spanning chunks are always
	// caught before any byte touches disk. Writers do not wait for it.
	proc.publishMu.Lock()
	window := proc.captureWindowLocked()
	entryVT := proc.buffer.VTStateAt(window.start)
	proc.publishMu.Unlock()
	projection, withheld := r.screenCaptured(ctx, proc, window, 0, !finalize)
	proc.publishMu.Lock()
	proc.withheld = recordWithheld(proc.withheld, window.head, window.start, withheld)
	proc.publishMu.Unlock()

	r.jobs.mu.Lock()
	discarded := proc.discarded
	isPTY := proc.kind == processKindPTY
	running := proc.running
	hasExit := proc.hasExit
	exitCode := proc.exitCode
	reason := proc.reason
	failure := proc.failure
	programStop := proc.programStopCode
	awaiting := proc.personWaits > 0
	startedAt := proc.startedAt
	finishedAt := proc.finishedAt
	confinement := proc.confinementLocked()
	originTool := proc.originTool
	toolCallID := proc.toolCallID
	hasOutput, lastActivity := proc.buffer.Activity()
	r.jobs.mu.Unlock()

	if discarded || st.closed.Load() {
		return nil
	}
	// Only finalizeLiveOutput may publish ended status; a coalesced live tick
	// that raced with process exit defers to finalizeLiveOutput so ended status
	// is never published before final data and durable retention.
	if !finalize && (!running || hasExit) {
		return nil
	}

	files := liveFilesOf(proc, outputDir)
	kindName, dataFiles, screeningUnavailable, heldSuffix, primaryVTStripped := r.buildLiveDataFiles(ctx, proc, isPTY, finalize, entryVT, projection, confinement)

	// Ask for the room of the data and the status together, and shorten the
	// data to it, before any file grows.
	var written int64
	for _, size := range st.onDisk {
		written += size
	}
	grant, err := sink.ReserveLiveFiles(ctx, files, liveStatusRoom+max(written, contentBytes(dataFiles)))
	if err != nil {
		return err
	}
	defer func() {
		// Final files belong to their rows once they are retained.
		if !st.finalized.Load() {
			sink.SettleLiveFiles(files, st.heldBytes())
		}
	}()
	if grant < liveStatusRoom {
		return errNoOutputRoom
	}
	capped := clipToRoom(dataFiles, grant-liveStatusRoom)

	if hook := st.testBeforeWriteHook; hook != nil {
		hook()
	}
	if st.closed.Load() {
		return nil
	}

	st.generation++
	gen := st.generation

	// 1. Atomically replace each data file first. Files that shrink go before
	// files that grow, so the files never need more than the grant.
	slices.SortStableFunc(dataFiles, func(a, b LiveEndedFile) int {
		return cmp.Compare(int64(len(a.Content))-st.onDisk[a.Leaf], int64(len(b.Content))-st.onDisk[b.Leaf])
	})
	fileMetas := make(map[string]LiveOutputFileMeta, len(dataFiles))
	for _, f := range dataFiles {
		if st.closed.Load() {
			return nil
		}
		meta, err := st.writeLeaf(files, f, gen)
		if err != nil {
			if finalize {
				// A stale "live" status must not stay when status.json itself is writable.
				publishFallbackEndedStatus(ctx, files, kindName, gen, hasExit, exitCode, reason, fileMetas)
			}
			return fmt.Errorf("publish live %s: %w", f.Leaf, err)
		}
		fileMetas[f.Leaf] = meta
	}

	// 2. Build trustworthy host status.json separately from untrusted payload.
	status, statusBytes, err := buildLiveOutputStatus(proc, kindName, gen, finalize, awaiting, hasExit, exitCode, reason, failure, programStop, confinement, projection, heldSuffix, primaryVTStripped, screeningUnavailable, capped, hasOutput, lastActivity, startedAt, finishedAt, fileMetas)
	if err != nil {
		return err
	}

	// 3. On finalization, retain final screened files + status durably BEFORE
	// publishing ended status.json. On retention error, record bounded safe
	// diagnostic code (never raw err.Error()) and do not mark finalized.
	var retainErr error
	if finalize {
		allFiles := append(append([]LiveEndedFile(nil), dataFiles...), LiveEndedFile{
			Leaf:           LiveStatusLeaf,
			Representation: "json",
			Content:        statusBytes,
			SHA256:         sha256Hex(statusBytes),
			Complete:       true,
		})
		if err := sink.RetainEndedFiles(ctx, LiveEndedRetention{
			SessionID: proc.SessionID,
			ProjectID: proc.ProjectID,
			Subdir:    files.Subdir,
			HostID:    files.HostID,
			ToolName:  originTool,
			ToolCall:  toolCallID,
			OutputDir: outputDir,
			Files:     allFiles,
		}); err != nil {
			retainErr = err
			status.FinalizationIncomplete = true
			status.RetentionDiagnostic = diagRetentionFailed
			if reEncoded, encodeErr := encodeLiveStatus(status); encodeErr == nil {
				statusBytes = reEncoded
			}
		}
	}

	if finalize && retainErr == nil {
		st.finalized.Store(true)
	}
	if st.closed.Load() && retainErr != nil {
		return retainErr
	}

	// 4. Atomically replace status.json LAST.
	if err := writeLiveStatus(files, statusBytes); err != nil {
		return fmt.Errorf("publish live %s: %w", LiveStatusLeaf, err)
	}
	st.published.Store(true)
	return retainErr
}

// writeLeaf replaces one data file and remembers its size.
func (s *liveOutputState) writeLeaf(files LiveFiles, f LiveEndedFile, generation uint64) (LiveOutputFileMeta, error) {
	if hook := s.testWriteFileHook; hook != nil {
		if err := hook(f.Leaf); err != nil {
			return LiveOutputFileMeta{}, err
		}
	}
	file := scratch.LiveOutputFile{Subdir: files.Subdir, HostID: files.HostID, Leaf: f.Leaf}
	if err := scratch.PublishLiveOutputFile(files.OutputDir, file, bytes.NewReader(f.Content)); err != nil {
		return LiveOutputFileMeta{}, err
	}
	if s.onDisk == nil {
		s.onDisk = map[string]int64{}
	}
	s.onDisk[f.Leaf] = int64(len(f.Content))
	rel, err := file.Path()
	return LiveOutputFileMeta{
		Path: "@output/" + rel, SHA256: f.SHA256, Bytes: int64(len(f.Content)),
		Generation: generation, Complete: f.Complete, Truncated: !f.Complete,
	}, err
}

// heldBytes is the room the written files and their next status need.
func (s *liveOutputState) heldBytes() int64 {
	if len(s.onDisk) == 0 {
		return 0
	}
	held := int64(liveStatusRoom)
	for _, size := range s.onDisk {
		held += size
	}
	return held
}

// cutTailJSONL retains the newest complete newline-terminated JSONL records
// whose total byte length does not exceed maxBytes.
func cutTailJSONL(data []byte, maxBytes int) []byte {
	if maxBytes <= 0 || len(data) == 0 {
		return nil
	}
	if len(data) <= maxBytes {
		return data
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	start := len(lines)
	used := 0
	for start > 0 {
		lineLen := len(lines[start-1]) + 1 // include trailing '\n'
		if used+lineLen > maxBytes {
			break
		}
		used += lineLen
		start--
	}
	if start == len(lines) {
		return nil
	}
	var out bytes.Buffer
	out.Grow(used)
	for i := start; i < len(lines); i++ {
		out.Write(lines[i])
		out.WriteByte('\n')
	}
	return out.Bytes()
}

// clipUTF8HeldSuffix trims at least holdBytes from the end of data while
// backing up to a valid UTF-8 rune boundary so multibyte runes are never split.
func clipUTF8HeldSuffix(data []byte, holdBytes int) ([]byte, int) {
	if holdBytes <= 0 || len(data) == 0 {
		return data, 0
	}
	if holdBytes >= len(data) {
		return nil, len(data)
	}
	cut := len(data) - holdBytes
	for cut > 0 && !utf8.RuneStart(data[cut]) {
		cut--
	}
	return data[:cut], len(data) - cut
}

// mapRenderedOffsetToRaw maps a rendered byte offset back into raw input bytes
// using the exact StreamSpan mapping returned by screening. If renderedOffset
// lands inside a redacted replacement token, it maps conservatively to that
// span's InputStart so raw coverage never overclaims past redacted output.
func mapRenderedOffsetToRaw(renderedOffset, rawLen int64, mappings []secretmatch.StreamSpan) int64 {
	if renderedOffset <= 0 || rawLen <= 0 {
		return 0
	}
	var outDelta int64
	for _, span := range mappings {
		if renderedOffset <= span.OutputStart {
			rawOff := renderedOffset - outDelta
			return max(int64(0), min(rawOff, rawLen))
		}
		if renderedOffset < span.OutputEnd {
			return max(int64(0), min(span.InputStart, rawLen))
		}
		outDelta += (span.OutputEnd - span.OutputStart) - (span.InputEnd - span.InputStart)
	}
	rawOff := renderedOffset - outDelta
	return max(int64(0), min(rawOff, rawLen))
}

func (r *Output) buildLiveDataFiles(
	ctx context.Context,
	proc *Process,
	isPTY, finalize bool,
	entryVT VTSnapshot,
	projection safeProjection,
	confinement JobConfinement,
) (kindName string, dataFiles []LiveEndedFile, screeningUnavailable bool, heldSuffix int, primaryVTStripped bool) {
	screeningUnavailable = !projection.Screened && !projection.Empty
	r.jobs.mu.Lock()
	projector := r.projector
	r.jobs.mu.Unlock()
	if isPTY {
		kindName = "terminal"
		var termBytes []byte
		if !screeningUnavailable && !projection.Empty {
			stripped, strippedAny := StripVTFrom(entryVT, projection.Text, finalize)
			primaryVTStripped = strippedAny
			uncertain := projection.UncertainSuffixBytes
			if strippedAny {
				if projector == nil {
					screeningUnavailable = true
				} else {
					rescreened, _, u, release, err := r.screenWindow(ctx, proc, projector, stripped, !finalize)
					release()
					if err != nil {
						screeningUnavailable = true
					} else {
						termBytes = []byte(rescreened)
						uncertain = u
					}
				}
			} else {
				termBytes = []byte(stripped)
			}
			if !finalize && !screeningUnavailable && uncertain > 0 {
				termBytes, heldSuffix = clipUTF8HeldSuffix(termBytes, uncertain)
			}
		}
		dataFiles = []LiveEndedFile{{
			Leaf:           "terminal.txt",
			Representation: "text",
			Content:        termBytes,
			SHA256:         sha256Hex(termBytes),
			Complete:       !projection.Truncated && !screeningUnavailable && heldSuffix == 0,
		}}
		return kindName, dataFiles, screeningUnavailable, heldSuffix, primaryVTStripped
	}
	kindName = "job"
	var outBytes []byte
	if !screeningUnavailable && !projection.Empty {
		outBytes = []byte(joinOutputChunks(projection.Chunks))
		if !finalize && projection.UncertainSuffixBytes > 0 {
			outBytes, heldSuffix = clipUTF8HeldSuffix(outBytes, projection.UncertainSuffixBytes)
		}
	}
	netBytes := encodeNetworkJSONL(confinement.Network())
	dataFiles = []LiveEndedFile{
		{
			Leaf:           "output.txt",
			Representation: "text",
			Content:        outBytes,
			SHA256:         sha256Hex(outBytes),
			Complete:       !projection.Truncated && !screeningUnavailable && heldSuffix == 0,
		},
		{
			Leaf:           "network.jsonl",
			Representation: "text",
			Content:        netBytes,
			SHA256:         sha256Hex(netBytes),
			Complete:       true,
		},
	}
	return kindName, dataFiles, screeningUnavailable, heldSuffix, false
}

func encodeNetworkJSONL(hosts []confine.EgressHost) []byte {
	if len(hosts) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, host := range hosts {
		if err := enc.Encode(host); err != nil {
			continue
		}
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
