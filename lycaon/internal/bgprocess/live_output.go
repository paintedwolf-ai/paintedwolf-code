package bgprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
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

// LiveOutputFileMeta binds one materialized output file to a specific status
// generation, SHA-256 content digest, and independent leaf completeness.
type LiveOutputFileMeta struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Bytes      int64  `json:"bytes"`
	Generation uint64 `json:"generation"`
	Complete   bool   `json:"complete"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// LiveOutputStatus is written atomically last to status.json in
// @output/jobs/<host-id>/ or @output/terminals/<host-id>/.
type LiveOutputStatus struct {
	SchemaVersion          int                           `json:"schema_version"`
	Kind                   string                        `json:"kind"`
	Handle                 string                        `json:"handle"`
	SessionID              string                        `json:"session_id"`
	Generation             uint64                        `json:"generation"`
	State                  string                        `json:"state"`
	Running                bool                          `json:"running"`
	Interrupted            bool                          `json:"interrupted,omitempty"`
	FinalizationIncomplete bool                          `json:"finalization_incomplete,omitempty"`
	RetentionDiagnostic    string                        `json:"retention_diagnostic,omitempty"`
	AwaitingApproval       bool                          `json:"awaiting_approval,omitempty"`
	ExitCode               *int                          `json:"exit_code,omitempty"`
	TerminationReason      string                        `json:"termination_reason,omitempty"`
	ExecFailure            *hostcmd.ExecFailure          `json:"exec_failure,omitempty"`
	ProgramStopCode        string                        `json:"program_stop_code,omitempty"`
	BoundaryRefusal        string                        `json:"boundary_refusal,omitempty"`
	SandboxRefusalCount    int                           `json:"sandbox_refusal_count,omitempty"`
	Truncated              bool                          `json:"truncated,omitempty"`
	EvictedBytes           int64                         `json:"evicted_bytes,omitempty"`
	ScreeningUnavailable   bool                          `json:"screening_unavailable,omitempty"`
	Capped                 bool                          `json:"capped,omitempty"`
	CursorStart            int64                         `json:"cursor_start"`
	CursorEnd              int64                         `json:"cursor_end"`
	VisibleEnd             *int64                        `json:"visible_end,omitempty"`
	HeldSuffixBytes        int64                         `json:"held_suffix_bytes,omitempty"`
	HasOutput              bool                          `json:"has_output"`
	LastActivityAt         string                        `json:"last_activity_at,omitempty"`
	StartedAt              string                        `json:"started_at,omitempty"`
	FinishedAt             string                        `json:"finished_at,omitempty"`
	Files                  map[string]LiveOutputFileMeta `json:"files"`
}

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

// LiveOutputSink connects bgprocess to the session @output directory and the
// durable output retention service.
type LiveOutputSink interface {
	SessionOutputDir(sessionID string) (string, bool)
	RetainEndedFiles(ctx context.Context, req LiveEndedRetention) error
	MaxSessionBytes() int64
}

// LiveRetainedBytesProvider is optionally implemented by LiveOutputSink to
// report durably retained session_output_views bytes (ordinary result views,
// reach views, and finalized live views) so live views share MaxSessionBytes.
type LiveRetainedBytesProvider interface {
	SessionRetainedBytes(ctx context.Context, sessionID string) int64
}

// liveSessionBudget subtracts durably retained bytes, when known, so live views
// contend fairly with ordinary result views.
func liveSessionBudget(ctx context.Context, sink LiveOutputSink, sessionID string) int64 {
	limit := sink.MaxSessionBytes()
	provider, ok := sink.(LiveRetainedBytesProvider)
	if limit <= 0 || !ok {
		return limit
	}
	return max(0, limit-max(0, provider.SessionRetainedBytes(ctx, sessionID)))
}

// liveOutputState coordinates coalesced publication without ever inverting
// lock order with processTable.mu:
//   - closed / finalized are lock-free atomics used to fence writes after disposal.
//   - timerMu ONLY guards timer and dirty and is NEVER held while calling into
//     jobs.mu, publishMu, or pubMu.
//   - pubMu serializes publications per handle. stop() is called ONLY outside
//     jobs.mu and drains pubMu so no in-flight rename or budget update can
//     complete after disposal returns.
type liveOutputState struct {
	closed    atomic.Bool
	published atomic.Bool
	finalized atomic.Bool

	timerMu sync.Mutex
	timer   *time.Timer
	dirty   bool

	pubMu      sync.Mutex
	generation uint64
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
	// Drain any in-flight publishLiveOutput outside jobs.mu so no rename or
	// budget accounting can outlive disposal.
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

// ReleaseLiveOutputBudget releases aggregate session byte accounting for one
// handle or, when handle is empty, for an entire closed session.
func (r *Registry) ReleaseLiveOutputBudget(sessionID, handle string) {
	if r == nil || r.Output == nil {
		return
	}
	r.Output.releaseLiveBudget(sessionID, handle)
}

// LiveOutputBudgetBytes returns the currently charged live-output bytes (on-disk
// leaves plus pending replacement reservations) for sessionID.
func (r *Registry) LiveOutputBudgetBytes(sessionID string) int64 {
	if r == nil || r.Output == nil {
		return 0
	}
	sessionID = strings.TrimSpace(sessionID)
	r.Output.liveBudgetMu.Lock()
	defer r.Output.liveBudgetMu.Unlock()
	var total int64
	for _, hb := range r.Output.liveBudget[sessionID] {
		total += hb.total()
	}
	return total
}

func (r *Output) releaseLiveBudget(sessionID, handle string) {
	sessionID = strings.TrimSpace(sessionID)
	handle = strings.TrimSpace(handle)
	r.liveBudgetMu.Lock()
	defer r.liveBudgetMu.Unlock()
	if r.liveBudget == nil {
		return
	}
	if handle == "" {
		delete(r.liveBudget, sessionID)
		return
	}
	if handles := r.liveBudget[sessionID]; handles != nil {
		delete(handles, handle)
		if len(handles) == 0 {
			delete(r.liveBudget, sessionID)
		}
	}
}

// handleLiveBudget tracks exact on-disk sizes per leaf plus peak pending bytes
// reserved during an in-flight replacement. Shrinks are never released before
// rename commits, and mixed-generation failures retain exact per-leaf charges.
type handleLiveBudget struct {
	leaves  map[string]int64
	pending int64
}

func (h *handleLiveBudget) leavesTotal() int64 {
	if h == nil {
		return 0
	}
	var sum int64
	for _, n := range h.leaves {
		sum += n
	}
	return sum
}

func (h *handleLiveBudget) total() int64 {
	if h == nil {
		return 0
	}
	return h.leavesTotal() + h.pending
}

// reserveLiveBudget atomically reserves peak replacement bytes for handle
// within maxSessionBytes across all competing handles in sessionID. It clips
// files in place if the peak mixed-generation size would exceed the remaining
// session allowance, and never releases shrunk bytes until after rename commits.
func (r *Output) reserveLiveBudget(sessionID, handle string, files []LiveEndedFile, maxSessionBytes int64) (capped bool) {
	r.liveBudgetMu.Lock()
	defer r.liveBudgetMu.Unlock()
	if r.liveBudget == nil {
		r.liveBudget = make(map[string]map[string]*handleLiveBudget)
	}
	if r.liveBudget[sessionID] == nil {
		r.liveBudget[sessionID] = make(map[string]*handleLiveBudget)
	}
	hb := r.liveBudget[sessionID][handle]
	if hb == nil {
		hb = &handleLiveBudget{leaves: make(map[string]int64)}
		r.liveBudget[sessionID][handle] = hb
	}

	if maxSessionBytes > 0 {
		var otherUsed int64
		for h, entry := range r.liveBudget[sessionID] {
			if h != handle {
				otherUsed += entry.total()
			}
		}
		avail := maxSessionBytes - otherUsed
		if avail < 0 {
			avail = 0
		}
		if peakBytes(hb.leaves, files) > avail {
			capped = true
			clipDataFilesToPeakBudget(hb.leaves, files, avail)
		}
	}

	oldTotal := hb.leavesTotal()
	peak := peakBytes(hb.leaves, files)
	if peak > oldTotal {
		hb.pending = peak - oldTotal
	} else {
		hb.pending = 0
	}
	return capped
}

func (r *Output) recordLeafWritten(sessionID, handle, leaf string, size int64) {
	r.liveBudgetMu.Lock()
	defer r.liveBudgetMu.Unlock()
	if r.liveBudget == nil || r.liveBudget[sessionID] == nil {
		return
	}
	hb := r.liveBudget[sessionID][handle]
	if hb == nil {
		return
	}
	oldSize := hb.leaves[leaf]
	hb.leaves[leaf] = size
	if size > oldSize {
		delta := size - oldSize
		if hb.pending >= delta {
			hb.pending -= delta
		} else {
			hb.pending = 0
		}
	}
}

func (r *Output) finishLiveBudgetReservation(sessionID, handle string) {
	r.liveBudgetMu.Lock()
	defer r.liveBudgetMu.Unlock()
	if r.liveBudget == nil || r.liveBudget[sessionID] == nil {
		return
	}
	if hb := r.liveBudget[sessionID][handle]; hb != nil {
		hb.pending = 0
	}
}

func peakBytes(oldLeaves map[string]int64, files []LiveEndedFile) int64 {
	seen := make(map[string]bool, len(files))
	var peak int64
	for _, f := range files {
		seen[f.Leaf] = true
		peak += max(oldLeaves[f.Leaf], int64(len(f.Content)))
	}
	for leaf, sz := range oldLeaves {
		if !seen[leaf] {
			peak += sz
		}
	}
	return peak
}

func clipDataFilesToPeakBudget(oldLeaves map[string]int64, files []LiveEndedFile, avail int64) {
	var oldSum int64
	for _, f := range files {
		oldSum += oldLeaves[f.Leaf]
	}
	headroom := avail - oldSum
	if headroom <= 0 {
		// Zero headroom: never allow any leaf to grow above its current on-disk
		// size (prevents mixed-generation growth before another leaf shrinks).
		for i := range files {
			limit := int(oldLeaves[files[i].Leaf])
			if len(files[i].Content) <= limit {
				continue
			}
			clipSingleLeaf(&files[i], limit)
		}
		return
	}
	var growIndices []int
	var totalGrow int64
	for i, f := range files {
		if int64(len(f.Content)) > oldLeaves[f.Leaf] {
			growIndices = append(growIndices, i)
			totalGrow += int64(len(f.Content)) - oldLeaves[f.Leaf]
		}
	}
	if totalGrow <= headroom || len(growIndices) == 0 {
		return
	}
	shareGrow := headroom / int64(len(growIndices))
	for _, idx := range growIndices {
		limit := int(oldLeaves[files[idx].Leaf] + shareGrow)
		clipSingleLeaf(&files[idx], limit)
	}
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
	subdir := scratch.JobOutputsSubdir
	if proc.kind == processKindPTY {
		subdir = scratch.TerminalOutputsSubdir
	}
	rel, err := scratch.LiveOutputDirRel(subdir, proc.Handle)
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
		_ = r.publishLiveOutput(ctx, proc, false)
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
	_ = r.publishLiveOutput(ctx, proc, false)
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

	// Screen the full retained window under publishMu so secrets spanning chunks
	// are always caught before any byte touches disk.
	proc.publishMu.Lock()
	projection := r.projectWindowOpts(ctx, proc, 0, !finalize)
	entryVT := proc.buffer.VTStateAt(projection.Head)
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
		r.releaseLiveBudget(proc.SessionID, proc.Handle)
		return nil
	}
	// Only finalizeLiveOutput may publish ended status; a coalesced live tick
	// that raced with process exit defers to finalizeLiveOutput so ended status
	// is never published before final data and durable retention.
	if !finalize && (!running || hasExit) {
		return nil
	}

	subdir, kindName, dataFiles, screeningUnavailable, heldSuffix, primaryVTStripped := r.buildLiveDataFiles(ctx, proc, isPTY, finalize, entryVT, projection, confinement)

	// Atomically reserve peak aggregate session byte budget BEFORE writing any
	// file so competing handles cannot concurrently overcommit MaxSessionBytes,
	// shrinks are not released until rename commits, and partial failures retain
	// exact per-leaf disk charges.
	capped := r.reserveLiveBudget(proc.SessionID, proc.Handle, dataFiles, liveSessionBudget(ctx, sink, proc.SessionID))
	defer r.finishLiveBudgetReservation(proc.SessionID, proc.Handle)

	if hook := st.testBeforeWriteHook; hook != nil {
		hook()
	}
	if st.closed.Load() {
		r.releaseLiveBudget(proc.SessionID, proc.Handle)
		return nil
	}

	st.generation++
	gen := st.generation

	// 1. Atomically replace each data file first; update per-leaf budget charge
	// immediately after each rename so partial failures stay accurately charged.
	fileMetas := make(map[string]LiveOutputFileMeta, len(dataFiles))
	for _, f := range dataFiles {
		if st.closed.Load() {
			r.releaseLiveBudget(proc.SessionID, proc.Handle)
			return nil
		}
		if hook := st.testWriteFileHook; hook != nil {
			if err := hook(f.Leaf); err != nil {
				if finalize {
					r.publishFallbackEndedStatus(outputDir, subdir, kindName, proc, gen, hasExit, exitCode, reason, fileMetas)
				}
				return fmt.Errorf("publish live %s: %w", f.Leaf, err)
			}
		}
		liveFile := scratch.LiveOutputFile{Subdir: subdir, HostID: proc.Handle, Leaf: f.Leaf}
		if err := scratch.PublishLiveOutputFile(outputDir, liveFile, bytes.NewReader(f.Content)); err != nil {
			if finalize {
				// Best-effort ended status with bounded safe diagnostic so a stale
				// "live" status is not stranded when status.json itself is writable.
				r.publishFallbackEndedStatus(outputDir, subdir, kindName, proc, gen, hasExit, exitCode, reason, fileMetas)
			}
			return fmt.Errorf("publish live %s: %w", f.Leaf, err)
		}
		r.recordLeafWritten(proc.SessionID, proc.Handle, f.Leaf, int64(len(f.Content)))
		rel, _ := liveFile.Path()
		fileMetas[f.Leaf] = LiveOutputFileMeta{
			Path:       "@output/" + rel,
			SHA256:     f.SHA256,
			Bytes:      int64(len(f.Content)),
			Generation: gen,
			Complete:   f.Complete,
			Truncated:  !f.Complete,
		}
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
			Leaf:           "status.json",
			Representation: "json",
			Content:        statusBytes,
			SHA256:         sha256Hex(statusBytes),
			Complete:       true,
		})
		if err := sink.RetainEndedFiles(ctx, LiveEndedRetention{
			SessionID: proc.SessionID,
			ProjectID: proc.ProjectID,
			Subdir:    subdir,
			HostID:    proc.Handle,
			ToolName:  originTool,
			ToolCall:  toolCallID,
			OutputDir: outputDir,
			Files:     allFiles,
		}); err != nil {
			retainErr = err
			status.FinalizationIncomplete = true
			status.RetentionDiagnostic = diagRetentionFailed
			if reEncoded, mErr := json.MarshalIndent(status, "", "  "); mErr == nil {
				reEncoded = append(reEncoded, '\n')
				statusBytes = reEncoded
			}
		}
	}

	if st.closed.Load() {
		r.releaseLiveBudget(proc.SessionID, proc.Handle)
		return nil
	}

	// 4. Atomically replace status.json LAST.
	statusFile := scratch.LiveOutputFile{Subdir: subdir, HostID: proc.Handle, Leaf: "status.json"}
	if err := scratch.PublishLiveOutputFile(outputDir, statusFile, bytes.NewReader(statusBytes)); err != nil {
		return fmt.Errorf("publish live status.json: %w", err)
	}
	st.published.Store(true)
	if finalize && retainErr == nil {
		st.finalized.Store(true)
		// Durable ownership has transferred to session_output_views; release
		// the transient live-output charge so ended bytes are charged once.
		r.releaseLiveBudget(proc.SessionID, proc.Handle)
	}
	return retainErr
}

func (r *Output) publishFallbackEndedStatus(
	outputDir, subdir, kindName string,
	proc *Process,
	gen uint64,
	hasExit bool,
	exitCode int,
	reason TerminationReason,
	files map[string]LiveOutputFileMeta,
) {
	status := LiveOutputStatus{
		SchemaVersion:          liveOutputSchemaVersion,
		Kind:                   kindName,
		Handle:                 proc.Handle,
		SessionID:              proc.SessionID,
		Generation:             gen,
		State:                  "ended",
		Running:                false,
		FinalizationIncomplete: true,
		RetentionDiagnostic:    diagFinalizationFailed,
		TerminationReason:      string(reason),
		FinishedAt:             time.Now().UTC().Format(time.RFC3339Nano),
		Files:                  files,
	}
	if hasExit {
		code := exitCode
		status.ExitCode = &code
	}
	encoded, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return
	}
	encoded = append(encoded, '\n')
	statusFile := scratch.LiveOutputFile{Subdir: subdir, HostID: proc.Handle, Leaf: "status.json"}
	_ = scratch.PublishLiveOutputFile(outputDir, statusFile, bytes.NewReader(encoded))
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
) (subdir, kindName string, dataFiles []LiveEndedFile, screeningUnavailable bool, heldSuffix int, primaryVTStripped bool) {
	screeningUnavailable = !projection.Screened && !projection.Empty
	r.jobs.mu.Lock()
	projector := r.projector
	r.jobs.mu.Unlock()
	if isPTY {
		subdir = scratch.TerminalOutputsSubdir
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
		return subdir, kindName, dataFiles, screeningUnavailable, heldSuffix, primaryVTStripped
	}
	subdir = scratch.JobOutputsSubdir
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
	return subdir, kindName, dataFiles, screeningUnavailable, heldSuffix, false
}

func buildLiveOutputStatus(
	proc *Process,
	kindName string,
	gen uint64,
	finalize, awaiting, hasExit bool,
	exitCode int,
	reason TerminationReason,
	failure *hostcmd.ExecFailure,
	programStop string,
	confinement JobConfinement,
	projection safeProjection,
	heldSuffix int,
	primaryVTStripped, screeningUnavailable, capped, hasOutput bool,
	lastActivity, startedAt, finishedAt time.Time,
	fileMetas map[string]LiveOutputFileMeta,
) (LiveOutputStatus, []byte, error) {
	stateStr := "live"
	effectiveRunning := true
	if finalize {
		stateStr = "ended"
		effectiveRunning = false
	}
	refusals := confinement.Refusals()
	boundaryRefusal := confinement.Report.BoundaryRefusal
	if boundaryRefusal == "" && len(refusals.Refusals) > 0 {
		boundaryRefusal = "sandbox_refused"
	}
	primaryLeaf := "output.txt"
	if kindName == "terminal" {
		primaryLeaf = "terminal.txt"
	}
	var visibleEnd *int64
	if !screeningUnavailable && !capped {
		if heldSuffix == 0 {
			v := projection.Next
			visibleEnd = &v
		} else if !primaryVTStripped {
			renderedLen := fileMetas[primaryLeaf].Bytes
			rawLen := max(int64(0), projection.Next-projection.Head)
			v := projection.Head + mapRenderedOffsetToRaw(renderedLen, rawLen, projection.Mappings)
			visibleEnd = &v
		}
	}
	status := LiveOutputStatus{
		SchemaVersion:        liveOutputSchemaVersion,
		Kind:                 kindName,
		Handle:               proc.Handle,
		SessionID:            proc.SessionID,
		Generation:           gen,
		State:                stateStr,
		Running:              effectiveRunning,
		AwaitingApproval:     awaiting,
		TerminationReason:    string(reason),
		ExecFailure:          failure,
		ProgramStopCode:      programStop,
		BoundaryRefusal:      boundaryRefusal,
		SandboxRefusalCount:  len(refusals.Refusals),
		Truncated:            projection.Truncated || capped,
		EvictedBytes:         projection.Head,
		ScreeningUnavailable: screeningUnavailable,
		Capped:               capped,
		CursorStart:          projection.Head,
		CursorEnd:            projection.Next,
		VisibleEnd:           visibleEnd,
		HeldSuffixBytes:      int64(heldSuffix),
		HasOutput:            hasOutput,
		Files:                fileMetas,
	}
	if finalize && hasExit {
		code := exitCode
		status.ExitCode = &code
	}
	if !lastActivity.IsZero() {
		status.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
	}
	if !startedAt.IsZero() {
		status.StartedAt = startedAt.UTC().Format(time.RFC3339Nano)
	}
	if finalize && !finishedAt.IsZero() {
		status.FinishedAt = finishedAt.UTC().Format(time.RFC3339Nano)
	}
	statusBytes, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return LiveOutputStatus{}, nil, err
	}
	statusBytes = append(statusBytes, '\n')
	return status, statusBytes, nil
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
