package main

import "time"

type runConfig struct {
	binary     string
	output     string
	scale      string
	iterations int
	prompts    int
	soak       time.Duration
	keep       bool
	// installed drives an installed release engine in a disposable account: its own
	// release configuration, no mock provider, so no prompt scenarios.
	installed bool
}

type report struct {
	Version     int                      `json:"version"`
	Mode        string                   `json:"mode"`
	StartedAt   time.Time                `json:"started_at"`
	DurationMS  float64                  `json:"duration_ms"`
	Scale       string                   `json:"scale"`
	Fixture     fixtureShape             `json:"fixture"`
	Iterations  int                      `json:"iterations"`
	Prompts     int                      `json:"prompts"`
	SoakSeconds float64                  `json:"soak_seconds,omitempty"`
	Metrics     map[string]metricSummary `json:"metrics"`
	Resources   resourceSummary          `json:"resources"`
	Correctness correctnessSummary       `json:"correctness"`
	Budgets     budgets                  `json:"budgets"`
	Violations  []string                 `json:"violations"`
	ScratchDir  string                   `json:"scratch_dir,omitempty"`
}

type metricSummary struct {
	Count  int     `json:"count"`
	MinMS  float64 `json:"min_ms"`
	MeanMS float64 `json:"mean_ms"`
	P50MS  float64 `json:"p50_ms"`
	P95MS  float64 `json:"p95_ms"`
	P99MS  float64 `json:"p99_ms"`
	MaxMS  float64 `json:"max_ms"`
}

type resourceSummary struct {
	Samples               int                   `json:"samples"`
	PeakRSSBytes          int64                 `json:"peak_rss_bytes,omitempty"`
	RSSGrowthBytes        int64                 `json:"rss_growth_bytes,omitempty"`
	PeakFDs               int                   `json:"peak_fds,omitempty"`
	FDGrowth              int                   `json:"fd_growth,omitempty"`
	PeakFDSample          *peakDescriptorSample `json:"peak_fd_sample,omitempty"`
	PeakAdmissionFDSample *peakDescriptorSample `json:"peak_admission_fd_sample,omitempty"`
	PeakHeapBytes         uint64                `json:"peak_heap_bytes,omitempty"`
	HeapGrowthBytes       int64                 `json:"heap_growth_bytes,omitempty"`
	PeakGoroutines        int                   `json:"peak_goroutines,omitempty"`
	GoroutineGrowth       int                   `json:"goroutine_growth,omitempty"`
	DBReaderMeanWaitMS    float64               `json:"db_reader_mean_wait_ms,omitempty"`
	DBWriterMeanWaitMS    float64               `json:"db_writer_mean_wait_ms,omitempty"`
	PeakDBReaderOpen      int                   `json:"peak_db_reader_open,omitempty"`
	PeakDBReaderInUse     int                   `json:"peak_db_reader_in_use,omitempty"`
	PeakDBWriterOpen      int                   `json:"peak_db_writer_open,omitempty"`
	PeakDBWriterInUse     int                   `json:"peak_db_writer_in_use,omitempty"`
	WALBytes              int64                 `json:"wal_bytes,omitempty"`
}

// peakDescriptorSample records bounded, privacy-safe descriptor class counts
// and workload correlation at the runtime sample where peak_fds occurred.
// It never contains filenames, paths, socket endpoints, or secret contents.
type peakDescriptorSample struct {
	Time             time.Time        `json:"time"`
	ProcessFDs       int              `json:"process_fds"`
	FDClasses        map[string]int   `json:"fd_classes,omitempty"`
	Reserved         map[string]int64 `json:"reserved,omitempty"`
	Unmanaged        int64            `json:"unmanaged,omitempty"`
	Goroutines       int              `json:"goroutines,omitempty"`
	WorkloadPhase    string           `json:"workload_phase,omitempty"`
	ActiveOperations map[string]int64 `json:"active_operations,omitempty"`
}

type correctnessSummary struct {
	HTTPFailures         int    `json:"http_failures"`
	EventCount           int    `json:"event_count"`
	DuplicateEventIDs    int    `json:"duplicate_event_ids"`
	PromptTurnsSettled   int    `json:"prompt_turns_settled"`
	StreamReplaysDone    int    `json:"stream_replays_done"`
	PerfRecordsDropped   uint64 `json:"perf_records_dropped"`
	SQLiteQuickCheck     string `json:"sqlite_quick_check"`
	Restarts             int    `json:"restarts"`
	RestartRecovered     bool   `json:"restart_recovered"`
	ReplayResetRecovered bool   `json:"replay_reset_recovered"`
	PostRestartEvents    int    `json:"post_restart_events"`
	SoakCycles           int    `json:"soak_cycles"`
}

// budgets are counted limits: resources, never latency.
type budgets struct {
	Resources map[string]float64 `json:"resources"`
}
