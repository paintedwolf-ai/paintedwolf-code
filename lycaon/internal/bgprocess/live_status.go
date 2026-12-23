package bgprocess

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/scratch"
)

// LiveStatusLeaf is the host-written status beside a job's data files.
const LiveStatusLeaf = "status.json"

// liveStatusRoom is the room every job keeps for its status, whatever the
// status will say at the end.
const liveStatusRoom = 8 << 10

// LiveDataLeaves lists the data files of a job or terminal folder.
func LiveDataLeaves(subdir string) []string {
	if subdir == scratch.TerminalOutputsSubdir {
		return []string{"terminal.txt"}
	}
	return []string{"output.txt", "network.jsonl"}
}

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

// ParseLiveOutputStatus reads a status file, or reports that it is not one.
func ParseLiveOutputStatus(raw []byte) (LiveOutputStatus, bool) {
	var status LiveOutputStatus
	if json.Unmarshal(raw, &status) != nil || status.SchemaVersion != liveOutputSchemaVersion {
		return LiveOutputStatus{}, false
	}
	return status, true
}

// NewLiveOutputStatus describes files whose own status is missing.
func NewLiveOutputStatus(files LiveFiles) LiveOutputStatus {
	status := LiveOutputStatus{SchemaVersion: liveOutputSchemaVersion, Kind: "job", Handle: files.HostID, SessionID: files.SessionID}
	if files.Subdir == scratch.TerminalOutputsSubdir {
		status.Kind = "terminal"
	}
	return status
}

// Interrupt encodes the status of a job that ended without final files. The
// time it ended is not known, so the status gives none.
func (s LiveOutputStatus) Interrupt(files map[string]LiveOutputFileMeta, reason string) ([]byte, error) {
	s.Files = files
	for leaf, meta := range files {
		s.HasOutput = s.HasOutput || (leaf != "network.jsonl" && meta.Bytes > 0)
		s.Truncated = s.Truncated || meta.Truncated
	}
	if s.State != "ended" {
		s.Generation++
		s.State, s.Running, s.AwaitingApproval, s.Interrupted = "ended", false, false, true
		if s.TerminationReason == "" {
			s.TerminationReason = reason
		}
	}
	return encodeLiveStatus(s)
}

// maxStatusFailureBytes bounds the only free text in a status. JSON may spend
// six bytes on one of these.
const maxStatusFailureBytes = 768

func boundedFailure(failure *hostcmd.ExecFailure) *hostcmd.ExecFailure {
	if failure == nil || len(failure.Detail) <= maxStatusFailureBytes {
		return failure
	}
	bounded := *failure
	bounded.Detail = CutTail(failure.Detail, maxStatusFailureBytes)
	return &bounded
}

func encodeLiveStatus(status LiveOutputStatus) ([]byte, error) {
	encoded, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, '\n')
	if len(encoded) > liveStatusRoom {
		return nil, fmt.Errorf("output status needs %d of %d bytes", len(encoded), liveStatusRoom)
	}
	return encoded, nil
}

func writeLiveStatus(files LiveFiles, encoded []byte) error {
	file := scratch.LiveOutputFile{Subdir: files.Subdir, HostID: files.HostID, Leaf: LiveStatusLeaf}
	return scratch.PublishLiveOutputFile(files.OutputDir, file, bytes.NewReader(encoded))
}

// publishFallbackEndedStatus ends the status of a job whose final data files
// could not all be written.
func publishFallbackEndedStatus(ctx context.Context, files LiveFiles, kindName string, gen uint64, hasExit bool, exitCode int, reason TerminationReason, metas map[string]LiveOutputFileMeta) {
	status := LiveOutputStatus{
		SchemaVersion: liveOutputSchemaVersion, Kind: kindName, Handle: files.HostID, SessionID: files.SessionID,
		Generation: gen, State: "ended", FinalizationIncomplete: true, RetentionDiagnostic: diagFinalizationFailed,
		TerminationReason: string(reason), FinishedAt: time.Now().UTC().Format(time.RFC3339Nano), Files: metas,
	}
	if hasExit {
		status.ExitCode = &exitCode
	}
	encoded, err := encodeLiveStatus(status)
	if err == nil {
		err = writeLiveStatus(files, encoded)
	}
	if err != nil {
		slog.WarnContext(ctx, "ended output status not written", "session_id", files.SessionID, "handle", files.HostID, "error", err)
	}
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
		ExecFailure:          boundedFailure(failure),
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
	statusBytes, err := encodeLiveStatus(status)
	return status, statusBytes, err
}
