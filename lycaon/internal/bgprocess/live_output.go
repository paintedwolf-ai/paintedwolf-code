package bgprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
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
	SchemaVersion        int                           `json:"schema_version"`
	Kind                 string                        `json:"kind"`
	Handle               string                        `json:"handle"`
	SessionID            string                        `json:"session_id"`
	Generation           uint64                        `json:"generation"`
	State                string                        `json:"state"`
	Running              bool                          `json:"running"`
	Interrupted          bool                          `json:"interrupted,omitempty"`
	AwaitingApproval     bool                          `json:"awaiting_approval,omitempty"`
	ExitCode             *int                          `json:"exit_code,omitempty"`
	TerminationReason    string                        `json:"termination_reason,omitempty"`
	ExecFailure          *hostcmd.ExecFailure          `json:"exec_failure,omitempty"`
	ProgramStopCode      string                        `json:"program_stop_code,omitempty"`
	BoundaryRefusal      string                        `json:"boundary_refusal,omitempty"`
	SandboxRefusalCount  int                           `json:"sandbox_refusal_count,omitempty"`
	Truncated            bool                          `json:"truncated,omitempty"`
	EvictedBytes         int64                         `json:"evicted_bytes,omitempty"`
	ScreeningUnavailable bool                          `json:"screening_unavailable,omitempty"`
	Capped               bool                          `json:"capped,omitempty"`
	CursorStart          int64                         `json:"cursor_start"`
	CursorEnd            int64                         `json:"cursor_end"`
	HasOutput            bool                          `json:"has_output"`
	LastActivityAt       string                        `json:"last_activity_at,omitempty"`
	StartedAt            string                        `json:"started_at,omitempty"`
	FinishedAt           string                        `json:"finished_at,omitempty"`
	Files                map[string]LiveOutputFileMeta `json:"files"`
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

type liveOutputState struct {
	mu           sync.Mutex
	generation   uint64
	timer        *time.Timer
	dirty        bool
	finalized    bool
	closed       bool
	lastOutput   int64
	lastNetwork  int64
	lastTerminal int64
}

func (s *liveOutputState) stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.dirty = false
	s.mu.Unlock()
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
	r.jobs.mu.Unlock()
	if sink == nil || silent {
		return
	}
	if immediate {
		r.publishLiveOutput(ctx, proc, false)
		return
	}
	st := &proc.liveOut
	st.mu.Lock()
	if st.closed || st.finalized {
		st.mu.Unlock()
		return
	}
	st.dirty = true
	if st.timer == nil {
		detached := context.WithoutCancel(ctx)
		st.timer = time.AfterFunc(liveOutputCoalesceWindow, func() {
			r.flushCoalescedLiveOutput(detached, proc)
		})
	}
	st.mu.Unlock()
}

func (r *Output) flushCoalescedLiveOutput(ctx context.Context, proc *Process) {
	st := &proc.liveOut
	st.mu.Lock()
	st.timer = nil
	if st.closed || st.finalized || !st.dirty {
		st.mu.Unlock()
		return
	}
	st.dirty = false
	st.mu.Unlock()
	r.publishLiveOutput(ctx, proc, false)
}

// FinalizeLiveOutput synchronously writes the final screened data files,
// retains them durably through LiveOutputSink, and publishes ended status.json last.
func (r *Output) finalizeLiveOutput(ctx context.Context, proc *Process) {
	if r == nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	sink := r.liveSink
	silent := proc.silent
	r.jobs.mu.Unlock()
	if sink == nil || silent {
		return
	}
	r.publishLiveOutput(ctx, proc, true)
}

func (r *Output) publishLiveOutput(ctx context.Context, proc *Process, finalize bool) {
	r.jobs.mu.Lock()
	sink := r.liveSink
	r.jobs.mu.Unlock()
	if sink == nil {
		return
	}
	outputDir, ok := sink.SessionOutputDir(proc.SessionID)
	if !ok || strings.TrimSpace(outputDir) == "" {
		return
	}

	st := &proc.liveOut
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || (st.finalized && !finalize) {
		return
	}
	if finalize && st.timer != nil {
		st.timer.Stop()
		st.timer = nil
		st.dirty = false
	}

	// Screen the full retained window under publishMu so secrets spanning chunks
	// are always caught before any byte touches disk.
	proc.publishMu.Lock()
	projection := r.projectWindow(ctx, proc, 0)
	proc.publishMu.Unlock()

	r.jobs.mu.Lock()
	isPTY := proc.kind == processKindPTY
	running := proc.running && !finalize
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

	screeningUnavailable := !projection.Screened && !projection.Empty
	var dataFiles []LiveEndedFile
	subdir := scratch.JobOutputsSubdir
	kindName := "job"
	if isPTY {
		subdir = scratch.TerminalOutputsSubdir
		kindName = "terminal"
		var termBytes []byte
		if !screeningUnavailable && !projection.Empty {
			stripped, strippedAny := StripVT(projection.Text, !running)
			if strippedAny {
				// Re-screen after VT stripping so secrets split across escape sequences are masked.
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

	// Enforce per-session byte cap on data files; preserve diagnostics in status.json on cap.
	capped := false
	if maxBytes := sink.MaxSessionBytes(); maxBytes > 0 {
		var total int64
		for _, f := range dataFiles {
			total += int64(len(f.Content))
		}
		if total > maxBytes {
			capped = true
			for i := range dataFiles {
				if len(dataFiles[i].Content) > 0 {
					cut := CutTail(string(dataFiles[i].Content), int(maxBytes/int64(len(dataFiles))))
					dataFiles[i].Content = []byte(cut)
					dataFiles[i].SHA256 = sha256Hex(dataFiles[i].Content)
					dataFiles[i].Complete = false
				}
			}
		}
	}

	st.generation++
	gen := st.generation

	// 1. Atomically replace each data file first.
	fileMetas := make(map[string]LiveOutputFileMeta, len(dataFiles))
	for _, f := range dataFiles {
		liveFile := scratch.LiveOutputFile{Subdir: subdir, HostID: proc.Handle, Leaf: f.Leaf}
		if err := scratch.PublishLiveOutputFile(outputDir, liveFile, bytes.NewReader(f.Content)); err != nil {
			return
		}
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
	if !running {
		stateStr = "ended"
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
		Running:              running,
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
	if hasExit {
		code := exitCode
		status.ExitCode = &code
	}
	if !lastActivity.IsZero() {
		status.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
	}
	if !startedAt.IsZero() {
		status.StartedAt = startedAt.UTC().Format(time.RFC3339Nano)
	}
	if !finishedAt.IsZero() {
		status.FinishedAt = finishedAt.UTC().Format(time.RFC3339Nano)
	}
	statusBytes, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return
	}
	statusBytes = append(statusBytes, '\n')

	// 3. On finalization, retain final screened files + status durably before
	// publishing ended status.json so restart recovery has authoritative blobs.
	if finalize {
		allFiles := append(append([]LiveEndedFile(nil), dataFiles...), LiveEndedFile{
			Leaf:           "status.json",
			Representation: "json",
			Content:        statusBytes,
			SHA256:         sha256Hex(statusBytes),
			Complete:       true,
		})
		_ = sink.RetainEndedFiles(ctx, LiveEndedRetention{
			SessionID: proc.SessionID,
			ProjectID: proc.ProjectID,
			Subdir:    subdir,
			HostID:    proc.Handle,
			ToolName:  originTool,
			ToolCall:  toolCallID,
			OutputDir: outputDir,
			Files:     allFiles,
		})
		st.finalized = true
	}

	// 4. Atomically replace status.json LAST.
	statusFile := scratch.LiveOutputFile{Subdir: subdir, HostID: proc.Handle, Leaf: "status.json"}
	_ = scratch.PublishLiveOutputFile(outputDir, statusFile, bytes.NewReader(statusBytes))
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
