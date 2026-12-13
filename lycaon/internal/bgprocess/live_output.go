package bgprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/scratch"
)

const (
	liveOutputCoalesceWindow = 40 * time.Millisecond
	liveOutputSchemaVersion  = 1
)

// LiveOutputFileMeta binds one materialized output file to a specific status
// generation and SHA-256 content digest.
type LiveOutputFileMeta struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Bytes      int64  `json:"bytes"`
	Generation uint64 `json:"generation"`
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
	RetentionError         string                        `json:"retention_error,omitempty"`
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

// liveOutputState coordinates coalesced publication without ever inverting
// lock order with processTable.mu:
//   - closed / finalized are lock-free atomics used to fence writes after disposal.
//   - timerMu ONLY guards timer and dirty and is NEVER held while calling into
//     jobs.mu, publishMu, or pubMu.
//   - pubMu serializes publications per handle and is NEVER acquired by stop().
type liveOutputState struct {
	closed    atomic.Bool
	finalized atomic.Bool

	timerMu sync.Mutex
	timer   *time.Timer
	dirty   bool

	pubMu      sync.Mutex
	generation uint64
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

func (r *Output) availableLiveBudget(sessionID, handle string, maxSessionBytes int64) int64 {
	if maxSessionBytes <= 0 {
		return 0
	}
	r.liveBudgetMu.Lock()
	defer r.liveBudgetMu.Unlock()
	var otherUsed int64
	for h, n := range r.liveBudget[sessionID] {
		if h != handle {
			otherUsed += n
		}
	}
	if otherUsed >= maxSessionBytes {
		return 0
	}
	return maxSessionBytes - otherUsed
}

func (r *Output) recordLiveBudget(sessionID, handle string, used int64) {
	r.liveBudgetMu.Lock()
	defer r.liveBudgetMu.Unlock()
	if r.liveBudget == nil {
		r.liveBudget = make(map[string]map[string]int64)
	}
	if r.liveBudget[sessionID] == nil {
		r.liveBudget[sessionID] = make(map[string]int64)
	}
	r.liveBudget[sessionID][handle] = used
}

// OutputPathForHandle returns the stable @output/jobs/<host-id>/ or
// @output/terminals/<host-id>/ path for a registered session handle.
func (r *Registry) OutputPathForHandle(sessionID, handle string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.jobs.mu.Lock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	r.jobs.mu.Unlock()
	if proc == nil {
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
	return r.publishLiveOutput(ctx, proc, true)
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
	projection := r.projectWindow(ctx, proc, 0)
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

	screeningUnavailable := !projection.Screened && !projection.Empty
	var dataFiles []LiveEndedFile
	subdir := scratch.JobOutputsSubdir
	kindName := "job"
	if isPTY {
		subdir = scratch.TerminalOutputsSubdir
		kindName = "terminal"
		var termBytes []byte
		if !screeningUnavailable && !projection.Empty {
			stripped, strippedAny := StripVTFrom(entryVT, projection.Text, finalize)
			if strippedAny {
				rescreened, err := r.ProjectCapturedText(ctx, proc.ProjectID, proc.RootSessionID, proc.SessionID, "capture.terminal", stripped)
				if err != nil {
					screeningUnavailable = true
				} else {
					termBytes = []byte(rescreened)
				}
			} else {
				termBytes = []byte(stripped)
			}
		}
		dataFiles = append(dataFiles, LiveEndedFile{
			Leaf:           "terminal.txt",
			Representation: "text",
			Content:        termBytes,
			SHA256:         sha256Hex(termBytes),
			Complete:       !projection.Truncated && !screeningUnavailable,
		})
	} else {
		var outBytes []byte
		if !screeningUnavailable && !projection.Empty {
			outBytes = []byte(joinOutputChunks(projection.Chunks))
		}
		netBytes := encodeNetworkJSONL(confinement.Network())
		dataFiles = append(dataFiles,
			LiveEndedFile{
				Leaf:           "output.txt",
				Representation: "text",
				Content:        outBytes,
				SHA256:         sha256Hex(outBytes),
				Complete:       !projection.Truncated && !screeningUnavailable,
			},
			LiveEndedFile{
				Leaf:           "network.jsonl",
				Representation: "text",
				Content:        netBytes,
				SHA256:         sha256Hex(netBytes),
				Complete:       true,
			},
		)
	}

	// Enforce aggregate per-session byte cap across competing handles; clip
	// network.jsonl on whole-line JSONL boundaries and preserve newest diagnostics.
	capped := false
	if maxBytes := sink.MaxSessionBytes(); maxBytes > 0 {
		avail := r.availableLiveBudget(proc.SessionID, proc.Handle, maxBytes)
		var total int64
		for _, f := range dataFiles {
			total += int64(len(f.Content))
		}
		if total > avail {
			capped = true
			clipDataFilesToBudget(dataFiles, avail)
		}
	}

	st.generation++
	gen := st.generation

	// 1. Atomically replace each data file first (fenced against concurrent disposal).
	fileMetas := make(map[string]LiveOutputFileMeta, len(dataFiles))
	var publishedBytes int64
	for _, f := range dataFiles {
		if st.closed.Load() {
			r.releaseLiveBudget(proc.SessionID, proc.Handle)
			return nil
		}
		liveFile := scratch.LiveOutputFile{Subdir: subdir, HostID: proc.Handle, Leaf: f.Leaf}
		if err := scratch.PublishLiveOutputFile(outputDir, liveFile, bytes.NewReader(f.Content)); err != nil {
			return fmt.Errorf("publish live %s: %w", f.Leaf, err)
		}
		publishedBytes += int64(len(f.Content))
		rel, _ := liveFile.Path()
		fileMetas[f.Leaf] = LiveOutputFileMeta{
			Path:       "@output/" + rel,
			SHA256:     f.SHA256,
			Bytes:      int64(len(f.Content)),
			Generation: gen,
		}
	}

	// 2. Build trustworthy host status.json separately from untrusted payload.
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
		return err
	}
	statusBytes = append(statusBytes, '\n')

	// 3. On finalization, retain final screened files + status durably BEFORE
	// publishing ended status.json. On retention error, record honest failure
	// diagnostics in status.json and do not mark finalized.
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
			status.RetentionError = err.Error()
			if reEncoded, mErr := json.MarshalIndent(status, "", "  "); mErr == nil {
				statusBytes = append(reEncoded, '\n')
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
	r.recordLiveBudget(proc.SessionID, proc.Handle, publishedBytes)
	if finalize && retainErr == nil {
		st.finalized.Store(true)
	}
	return retainErr
}

func clipDataFilesToBudget(files []LiveEndedFile, budget int64) {
	if budget <= 0 {
		for i := range files {
			files[i].Content = nil
			files[i].SHA256 = sha256Hex(nil)
			files[i].Complete = false
		}
		return
	}
	nonEmpty := 0
	for _, f := range files {
		if len(f.Content) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty == 0 {
		return
	}
	share := int(budget / int64(nonEmpty))
	for i := range files {
		if len(files[i].Content) <= share {
			continue
		}
		if files[i].Leaf == "network.jsonl" {
			files[i].Content = cutTailJSONL(files[i].Content, share)
		} else {
			files[i].Content = []byte(CutTail(string(files[i].Content), share))
		}
		files[i].SHA256 = sha256Hex(files[i].Content)
		files[i].Complete = false
	}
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

func encodeNetworkJSONL(hosts []confine.EgressHost) []byte {
	if len(hosts) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, host := range hosts {
		_ = enc.Encode(host)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
