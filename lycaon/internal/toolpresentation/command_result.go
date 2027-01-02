package toolpresentation

import (
	"encoding/json"
	"slices"

	"github.com/charmbracelet/x/ansi"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// CommandResultProjectsStreams reports whether the provider replaces the result envelope with stream text.
func CommandResultProjectsStreams(tool string) bool {
	return tool == toolcontract.ToolCommand
}

// DecodeCommandResult decodes the outcome bound to a host program receipt.
func DecodeCommandResult(content string, receipt *api.CommandProgramReceipt) (CommandResult, string, bool) {
	if receipt == nil || receipt.ID == "" {
		return CommandResult{}, "", false
	}
	prefix, body, suffix, ok := hostmarker.SplitToolJSONBody(content)
	if !ok || prefix != "" {
		return CommandResult{}, "", false
	}
	var state CommandResult
	if json.Unmarshal([]byte(body), &state) != nil || state.ProgramID != receipt.ID || state.State != receipt.State || state.Status == nil {
		return CommandResult{}, "", false
	}
	if receipt.StatusCode != nil && *receipt.StatusCode != *state.Status {
		return CommandResult{}, "", false
	}
	if !slices.Contains(api.AllCommandProgramStateValues(), state.State) {
		return CommandResult{}, "", false
	}
	var windows struct {
		Outputs []api.CommandProgramOutputWindow `json:"outputs"`
	}
	if json.Unmarshal([]byte(body), &windows) != nil {
		return CommandResult{}, "", false
	}
	state.Windows = windows.Outputs
	return state, suffix, true
}

// Streams returns the stdout and stderr displayed in the provider request.
func (p CommandResult) Streams() (stdout, stderr string) {
	return ansi.Strip(p.Stdout), ansi.Strip(p.Stderr)
}

// StreamLines returns the lines of each displayed stream. Terminal sequences
// are removed line by line, so the lines stay those the windows count.
func (p CommandResult) StreamLines() (stdout, stderr []string) {
	return strippedLines(p.Stdout), strippedLines(p.Stderr)
}

func strippedLines(stream string) []string {
	lines := textfile.SplitLines(stream)
	for i, line := range lines {
		lines[i] = ansi.Strip(line)
	}
	return lines
}

// CommandResult holds the decoded command result and its presentation fields.
type CommandResult struct {
	commandResultMetadata
	ProgramID string `json:"program_id"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	// Windows says which part of each stream Stdout and Stderr hold.
	Windows []api.CommandProgramOutputWindow `json:"-"`
	Refusal *struct {
		Code            string                         `json:"code"`
		Feedback        string                         `json:"feedback"`
		Details         json.RawMessage                `json:"details"`
		DeliveryFailure *commandRefusalDeliveryFailure `json:"delivery_failure"`
	} `json:"refusal"`
}

type commandResultMetadata struct {
	State                    api.CommandProgramState `json:"state"`
	Status                   *int                    `json:"status"`
	Outputs                  []commandStreamMetadata `json:"outputs,omitempty"`
	EndedJobs                []CommandEndedJob       `json:"ended_jobs,omitempty"`
	OmittedEndedJobs         int                     `json:"omitted_ended_jobs,omitempty"`
	NotStarted               json.RawMessage         `json:"not_started,omitempty"`
	OmittedNotStarted        int                     `json:"omitted_not_started,omitempty"`
	NonzeroExecutions        []commandExitMetadata   `json:"nonzero_executions,omitempty"`
	OmittedNonzeroExecutions int                     `json:"omitted_nonzero_executions,omitempty"`
	CompletedEffects         int                     `json:"completed_effects,omitempty"`
	UncertainEffects         int                     `json:"uncertain_effects,omitempty"`
	ChangedFiles             []string                `json:"changed_files,omitempty"`
	OmittedChangedFiles      int                     `json:"omitted_changed_files,omitempty"`
	ChangedFilesPath         string                  `json:"changed_files_path,omitempty"`
	ChangedFilesTruncated    bool                    `json:"changed_files_truncated,omitempty"`
	UnlistedEffects          []string                `json:"unlisted_effects,omitempty"`
	CPUTimeUnmeasured        bool                    `json:"cpu_time_unmeasured,omitempty"`
	Resume                   *commandResume          `json:"resume,omitempty"`
	Refusal                  *commandRefusalMetadata `json:"refusal,omitempty"`
}

// CommandEndedJob is a job that the command waited for. Its report is shown as
// text of its own, beside the metadata.
type CommandEndedJob struct {
	Handle    string          `json:"handle"`
	Report    string          `json:"report,omitempty"`
	NextCalls json.RawMessage `json:"next_calls,omitempty"`
}

// commandResume is how to continue an interrupted command, or why it cannot be.
type commandResume struct {
	Command     string `json:"command,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
	Unavailable string `json:"unavailable,omitempty"`
}

type commandStreamMetadata struct {
	Stream       string                         `json:"stream"`
	TotalBytes   int64                          `json:"total_bytes"`
	TotalLines   int64                          `json:"total_lines"`
	Complete     bool                           `json:"complete"`
	Truncated    bool                           `json:"truncated"`
	OmittedLines int64                          `json:"omitted_lines,omitempty"`
	OutputPath   string                         `json:"output_path"`
	Limit        *api.CommandProgramOutputLimit `json:"limit,omitempty"`
}

type commandExitMetadata struct {
	StatusCode *int `json:"status_code"`
	Span       struct {
		Line int `json:"line"`
	} `json:"span"`
}

type commandRefusalMetadata struct {
	Code            string                         `json:"code"`
	DeliveryFailure *commandRefusalDeliveryFailure `json:"delivery_failure,omitempty"`
	DetailsRetained bool                           `json:"details_retained,omitempty"`
	ResultMessageID string                         `json:"result_message_id,omitempty"`
}

type commandRefusalDeliveryFailure struct {
	Kind     string `json:"kind"`
	Capacity *struct {
		LimitID      string `json:"limit_id"`
		ResourceUnit string `json:"resource_unit"`
		Maximum      int64  `json:"maximum"`
		Observed     int64  `json:"observed"`
	} `json:"capacity,omitempty"`
}

func (p *CommandResult) projectRefusal(messageID string, receipt *api.CommandProgramReceipt) (string, bool) {
	refusal := p.Refusal
	if refusal == nil {
		return "", true
	}
	if refusal.Code == "" || (receipt.StopCode != "" && refusal.Code != receipt.StopCode) ||
		(receipt.StopCode == "" && receipt.State != api.CommandProgramStateRunning) {
		return "", false
	}
	metadata := &commandRefusalMetadata{Code: refusal.Code, DeliveryFailure: refusal.DeliveryFailure}
	if len(refusal.Details) > 0 && string(refusal.Details) != "null" {
		if messageID == "" {
			return "", false
		}
		metadata.DetailsRetained = true
		metadata.ResultMessageID = messageID
	}
	p.commandResultMetadata.Refusal = metadata
	return refusal.Feedback, true
}

// Presentation returns the model-facing metadata and refusal text.
func (p CommandResult) Presentation(messageID string, receipt *api.CommandProgramReceipt) (metadata []byte, feedback string, ok bool) {
	feedback, ok = p.projectRefusal(messageID, receipt)
	if !ok {
		return nil, "", false
	}
	p.EndedJobs = slices.Clone(p.EndedJobs)
	for i := range p.EndedJobs {
		p.EndedJobs[i].Report = ""
	}
	metadata, err := literaljson.Marshal(p.commandResultMetadata)
	return metadata, feedback, err == nil
}
