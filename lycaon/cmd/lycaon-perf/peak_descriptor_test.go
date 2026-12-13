package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

func TestExtractPeakDescriptorSampleBoundedAndPrivacySafe(t *testing.T) {
	ts := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	rec := observability.PerformanceRecord{
		Time: ts,
		Kind: "runtime",
		Runtime: &observability.RuntimeSample{
			HeapAllocBytes: 1024,
			Goroutines:     420,
			Gauges: map[string]int64{
				"process_fds":                           156,
				"descriptor_unmanaged":                  112,
				"descriptor_reserved_watch":             4,
				"descriptor_reserved_transient":         10,
				"descriptor_reserved_scan":              0,
				"process_fd_class_file":                 98,
				"process_fd_class_socket":               42,
				"process_fd_class_pipe":                 12,
				"process_fd_class_anon_inode_eventpoll": 2,
				"process_fd_class_anon_inode_pidfd":     1,
				"process_fd_class_anon_inode_inotify":   1,
				"process_fd_class_/home/alice/.ssh/key": 99,
				"process_fd_class_127.0.0.1:8080":       99,
				"active_op_prompt.run":                  1,
				"active_op_http.request":                2,
				"active_op_secret/path:127.0.0.1":       5,
				"descriptor_reserved_/etc/passwd":       7,
			},
		},
	}

	sample := extractPeakDescriptorSample(rec, "prompt_scenarios")
	if sample == nil {
		t.Fatal("extractPeakDescriptorSample returned nil")
	}
	if sample.ProcessFDs != 156 || sample.Unmanaged != 112 || sample.Goroutines != 420 || sample.WorkloadPhase != "prompt_scenarios" {
		t.Fatalf("unexpected peak sample metadata: %+v", sample)
	}
	if sample.FDClasses["file"] != 98 || sample.FDClasses["socket"] != 42 || sample.FDClasses["pipe"] != 12 {
		t.Fatalf("missing expected bounded FD classes: %+v", sample.FDClasses)
	}
	if len(sample.FDClasses) != 6 {
		t.Fatalf("unexpected FDClasses count = %d (%+v), want 6", len(sample.FDClasses), sample.FDClasses)
	}
	if sample.Reserved["watch"] != 4 || sample.Reserved["transient"] != 10 || len(sample.Reserved) != 2 {
		t.Fatalf("unexpected Reserved map: %+v", sample.Reserved)
	}
	if sample.ActiveOperations["prompt.run"] != 1 || sample.ActiveOperations["http.request"] != 2 || len(sample.ActiveOperations) != 2 {
		t.Fatalf("unexpected ActiveOperations map: %+v", sample.ActiveOperations)
	}

	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatalf("marshal peak sample: %v", err)
	}
	text := string(raw)
	for _, forbidden := range []string{"alice", ".ssh", "127.0.0.1", "passwd", "secret", "/"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("serialized peak sample leaked forbidden token %q: %s", forbidden, text)
		}
	}
}

func TestCollectInternalPerformanceRetainsPeakFDSampleAndKeepsBudgetAt128(t *testing.T) {
	var limits budgets
	if err := json.Unmarshal(budgetJSON, &limits); err != nil {
		t.Fatalf("unmarshal budgets.json: %v", err)
	}
	if limits.Resources["peak_fds"] != 128 {
		t.Fatalf("peak_fds budget = %v, want 128 (must remain untouched)", limits.Resources["peak_fds"])
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux process_fds capture only")
	}

	perfPath := filepath.Join(t.TempDir(), "performance.jsonl")
	t0 := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	t2 := t0.Add(2 * time.Second)
	t3 := t0.Add(3 * time.Second)

	baseGauges := func(fds int64, fileFDs int64, op string) map[string]int64 {
		g := map[string]int64{
			"db_reader_wait_ns": 0, "db_writer_wait_ns": 0,
			"db_reader_wait_count": 0, "db_writer_wait_count": 0,
			"db_reader_open": 4, "db_reader_in_use": 1,
			"db_writer_open": 1, "db_writer_in_use": 1,
			"process_fds":               fds,
			"descriptor_unmanaged":      fds - 4,
			"descriptor_reserved_watch": 4,
			"process_fd_class_file":     fileFDs,
			"process_fd_class_socket":   fds - fileFDs,
		}
		if op != "" {
			g["active_op_"+op] = 1
		}
		return g
	}

	records := []observability.PerformanceRecord{
		{Time: t1, Kind: "runtime", Runtime: &observability.RuntimeSample{HeapAllocBytes: 1000, Goroutines: 50, Gauges: baseGauges(40, 20, "http.request")}},
		{Time: t2, Kind: "runtime", Runtime: &observability.RuntimeSample{HeapAllocBytes: 2000, Goroutines: 820, Gauges: baseGauges(156, 120, "prompt.run")}},
		{Time: t3, Kind: "runtime", Runtime: &observability.RuntimeSample{HeapAllocBytes: 1500, Goroutines: 60, Gauges: baseGauges(42, 22, "")}},
	}
	// The controller sampled a larger transient before the classified prompt snapshot.
	records[1].Runtime.Gauges["admission_fds"] = 160
	records[1].Runtime.Gauges["admission_fd_sample_unix_nano"] = t1.UnixNano()

	var buf strings.Builder
	for _, r := range records {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal record: %v", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(perfPath, []byte(buf.String()), 0o600); err != nil {
		t.Fatalf("write perf capture: %v", err)
	}

	state := &runState{
		perfPath:         perfPath,
		workloadBaseline: t0,
		workloadEnd:      t3.Add(time.Second),
		metrics:          newMeasurements(),
		phases: []workloadPhaseSpan{
			{phase: "query_scenarios", start: t0, end: t1.Add(500 * time.Millisecond)},
			{phase: "prompt_scenarios", start: t1.Add(500 * time.Millisecond), end: t3},
		},
	}
	var resources resourceSummary
	if err := state.collectInternalPerformance(&resources); err != nil {
		t.Fatalf("collectInternalPerformance: %v", err)
	}
	if resources.PeakFDs != 160 {
		t.Fatalf("PeakFDs = %d, want combined peak 160", resources.PeakFDs)
	}
	admission := resources.PeakAdmissionFDSample
	if admission == nil || admission.ProcessFDs != 160 || !admission.Time.Equal(t1) || admission.WorkloadPhase != state.phaseAt(t1) || len(admission.FDClasses) != 0 || len(admission.ActiveOperations) != 0 {
		t.Fatalf("admission peak borrowed another sample's attribution: %+v", admission)
	}

	if resources.PeakFDSample == nil {
		t.Fatal("PeakFDSample was nil")
	}
	if resources.PeakFDSample.ProcessFDs != 156 || resources.PeakFDSample.FDClasses["file"] != 120 || resources.PeakFDSample.FDClasses["socket"] != 36 {
		t.Fatalf("unexpected PeakFDSample: %+v", resources.PeakFDSample)
	}
	if resources.PeakFDSample.WorkloadPhase != "prompt_scenarios" || resources.PeakFDSample.ActiveOperations["prompt.run"] != 1 {
		t.Fatalf("unexpected workload correlation: %+v", resources.PeakFDSample)
	}
}

func TestPeakPhaseUsesDeepestContainingSpanAfterBothFinish(t *testing.T) {
	var state runState
	outer := state.trackPhase("query_scenarios")
	inner := state.trackPhase("concurrent_bootstrap")
	sample := time.Now()
	inner()
	outer()
	if phase := state.phaseAt(sample); phase != "concurrent_bootstrap" {
		t.Fatalf("peak workload phase = %q", phase)
	}
}
