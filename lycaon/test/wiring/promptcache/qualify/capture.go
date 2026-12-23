// Package qualify evaluates recorded host wire captures offline: it replays a
// base and a candidate capture of the same cell through one provider cache
// model and judges the candidate by placement efficiency, host properties
// visible on the wire, and modeled cost against the base.
package qualify

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Exchange is one recorded model request.
type Exchange struct {
	Sequence   int                 `json:"sequence"`
	Method     string              `json:"method"`
	Path       string              `json:"path"`
	Route      string              `json:"route"`
	RouteID    string              `json:"route_id"`
	Model      string              `json:"model"`
	Producer   string              `json:"producer"`
	SessionID  string              `json:"session_id,omitempty"`
	StepIndex  int                 `json:"step_index"`
	Host       string              `json:"host"`
	Headers    map[string][]string `json:"headers"`
	RawBody    json.RawMessage     `json:"raw_body,omitempty"`
	StatusCode int                 `json:"status_code"`
	// SentAfterResponses is how many responses the loopback provider had
	// finished when this request arrived.
	SentAfterResponses *int `json:"sent_after_responses"`
	// ResponseRank is the order in which the provider finished this
	// exchange's response, from 1; zero means it never finished.
	ResponseRank *int `json:"response_rank"`
}

// Completion is the work a capture's host run verified before teardown.
type Completion struct {
	FilesRead              int  `json:"files_read"`
	WriteVerified          bool `json:"write_verified"`
	WorkerJobsCompleted    int  `json:"worker_jobs_completed"`
	PeakWorkerOverlap      int  `json:"peak_worker_overlap"`
	WorkerPayloadsVerified bool `json:"worker_payloads_verified"`
	RestartBootsCompleted  int  `json:"restart_boots_completed"`
	RecallStep1IndexOK     bool `json:"recall_step1_index_ok"`
	RecallStep2RecordOK    bool `json:"recall_step2_record_ok"`
	RecallSentinelOnWire   bool `json:"recall_sentinel_on_wire"`
	RecallSourceVerified   bool `json:"recall_source_verified"`
}

// Summary describes the cell a capture belongs to and how its run ended.
type Summary struct {
	CellID               string     `json:"cell_id"`
	Workload             string     `json:"workload"`
	WindowMode           string     `json:"window_mode"`
	WindowTokens         int        `json:"window_tokens"`
	CompactionWindows    []int      `json:"observed_compaction_windows"`
	Route                string     `json:"route"`
	RouteID              string     `json:"route_id"`
	Model                string     `json:"model"`
	DeciderMode          string     `json:"decider_mode"`
	Outcome              string     `json:"outcome"`
	TotalExchanges       int        `json:"total_exchanges"`
	CoordinatorCalls     int        `json:"coordinator_calls"`
	WorkerCalls          int        `json:"worker_calls"`
	UtilityCalls         int        `json:"utility_calls"`
	Boot1PostBootBlocked int        `json:"boot1_post_boot_blocked"`
	Boot2PostBootBlocked int        `json:"boot2_post_boot_blocked"`
	PostBootBlocked      int        `json:"post_boot_blocked"`
	BlockedEgress        []any      `json:"blocked_egress,omitempty"`
	Completion           Completion `json:"completion"`
}

// Capture is one cell's recorded exchanges and summary.
type Capture struct {
	Summary   Summary
	Exchanges []Exchange
}

// LoadCapture reads the JSONL capture format: one exchange record per request
// and one summary record.
func LoadCapture(path string) (Capture, error) {
	f, err := os.Open(path)
	if err != nil {
		return Capture{}, err
	}
	defer f.Close()
	var c Capture
	sawSummary := false
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		var rec struct {
			RecordType string    `json:"record_type"`
			Exchange   *Exchange `json:"exchange"`
			Summary    *Summary  `json:"summary"`
		}
		if err := json.Unmarshal([]byte(text), &rec); err != nil {
			return Capture{}, fmt.Errorf("%s line %d: %w", path, line, err)
		}
		switch {
		case rec.RecordType == "exchange" && rec.Exchange != nil:
			c.Exchanges = append(c.Exchanges, *rec.Exchange)
		case rec.RecordType == "summary" && rec.Summary != nil && !sawSummary:
			c.Summary = *rec.Summary
			sawSummary = true
		default:
			return Capture{}, fmt.Errorf("%s line %d: unexpected %q record", path, line, rec.RecordType)
		}
	}
	if err := scanner.Err(); err != nil {
		return Capture{}, fmt.Errorf("%s: %w", path, err)
	}
	if !sawSummary {
		return Capture{}, fmt.Errorf("%s: no summary record", path)
	}
	return c, nil
}
