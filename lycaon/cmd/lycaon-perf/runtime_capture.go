package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/observability"
)

// meanWaitMS is the average time one blocked connection request waited. The
// pool's wait totals are cumulative, so their ratio does not grow with run length.
func meanWaitMS(gauges map[string]int64, pool string) float64 {
	count := gauges[pool+"_wait_count"]
	if count == 0 {
		return 0
	}
	return float64(gauges[pool+"_wait_ns"]) / float64(count) / 1e6
}

func (s *runState) collectInternalPerformance(resources *resourceSummary) error {
	if s.workloadBaseline.IsZero() || !s.workloadEnd.After(s.workloadBaseline) {
		return fmt.Errorf("performance capture requires a completed workload interval")
	}
	file, err := os.Open(s.perfPath)
	if err != nil {
		return fmt.Errorf("open performance capture: %w", err)
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	var firstRuntime, lastRuntime *observability.RuntimeSample
	var firstRuntimeTime, lastRuntimeTime time.Time
	hasRuntime := false
	var descriptorSamples []processResourceSample
	for scanner.Scan() {
		var record observability.PerformanceRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("decode performance record: %w", err)
		}
		if record.Kind == observability.PerformanceRecordOperation {
			s.metrics.add("internal."+record.Operation, float64(record.DurationUS)/1000)
		}
		if record.Kind == observability.PerformanceRecordCapture && record.Runtime != nil {
			s.correctness.PerfRecordsDropped += record.Runtime.RecordsDropped
		}
		if record.Kind != observability.PerformanceRecordRuntime {
			continue
		}
		if record.Time.IsZero() || record.Runtime == nil || record.Runtime.HeapAllocBytes == 0 || record.Runtime.Goroutines <= 0 {
			return fmt.Errorf("performance capture has incomplete runtime measurement")
		}
		for _, name := range []string{
			"db_reader_wait_ns", "db_writer_wait_ns", "db_reader_wait_count", "db_writer_wait_count",
			"db_reader_open", "db_reader_in_use", "db_writer_open", "db_writer_in_use",
		} {
			if value, ok := record.Runtime.Gauges[name]; !ok || value < 0 {
				return fmt.Errorf("performance capture has missing or invalid %s measurement", name)
			}
		}
		if descriptors.ClassifiedDescriptorCapture {
			value, present := record.Runtime.Gauges["process_fds"]
			if !present || value <= 0 || uint64(value) > uint64(^uint(0)>>1) {
				return fmt.Errorf("performance capture has missing or invalid process descriptor measurement")
			}
			resources.PeakFDs = max(resources.PeakFDs, int(value))
			if resources.PeakFDSample == nil || int(value) > resources.PeakFDSample.ProcessFDs {
				resources.PeakFDSample = extractPeakDescriptorSample(record, s.phaseAt(record.Time))
			}
			// Admission may observe a transient between classified samples. Keep its original growth and peak input.
			if admission, ok := record.Runtime.Gauges["admission_fds"]; ok {
				stamp := record.Runtime.Gauges["admission_fd_sample_unix_nano"]
				if admission < 0 || stamp <= 0 {
					return fmt.Errorf("performance capture has invalid admission descriptor measurement")
				}
				at := time.Unix(0, stamp).UTC()
				resources.PeakFDs = max(resources.PeakFDs, int(admission))
				if resources.PeakAdmissionFDSample == nil || int(admission) > resources.PeakAdmissionFDSample.ProcessFDs {
					resources.PeakAdmissionFDSample = &peakDescriptorSample{Time: at, ProcessFDs: int(admission), WorkloadPhase: s.phaseAt(at)}
				}
				value = admission
			}
			if !record.Time.Before(s.workloadBaseline) && !record.Time.After(s.workloadEnd) {
				descriptorSamples = append(descriptorSamples, processResourceSample{fds: int(value)})
			}
		}
		copy := *record.Runtime
		hasRuntime = true
		if !record.Time.Before(s.workloadBaseline) && !record.Time.After(s.workloadEnd) {
			if firstRuntime == nil {
				firstRuntime = &copy
				firstRuntimeTime = record.Time
			}
			lastRuntime = &copy
			lastRuntimeTime = record.Time
		}
		resources.PeakHeapBytes = max(resources.PeakHeapBytes, copy.HeapAllocBytes)
		resources.PeakGoroutines = max(resources.PeakGoroutines, copy.Goroutines)
		resources.DBReaderMeanWaitMS = max(resources.DBReaderMeanWaitMS, meanWaitMS(copy.Gauges, "db_reader"))
		resources.DBWriterMeanWaitMS = max(resources.DBWriterMeanWaitMS, meanWaitMS(copy.Gauges, "db_writer"))
		resources.PeakDBReaderOpen = max(resources.PeakDBReaderOpen, int(copy.Gauges["db_reader_open"]))
		resources.PeakDBReaderInUse = max(resources.PeakDBReaderInUse, int(copy.Gauges["db_reader_in_use"]))
		resources.PeakDBWriterOpen = max(resources.PeakDBWriterOpen, int(copy.Gauges["db_writer_open"]))
		resources.PeakDBWriterInUse = max(resources.PeakDBWriterInUse, int(copy.Gauges["db_writer_in_use"]))
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read performance capture: %w", err)
	}
	if !hasRuntime {
		return fmt.Errorf("performance capture has no runtime samples")
	}
	if firstRuntime == nil || lastRuntime == nil || !lastRuntimeTime.After(firstRuntimeTime) {
		if s.cfg.soak > 0 {
			return fmt.Errorf("performance capture needs distinct pre-shutdown workload runtime samples for soak growth")
		}
		return nil
	}
	if descriptors.ClassifiedDescriptorCapture {
		resources.FDGrowth = summarizeResourceSamples(descriptorSamples, 0).FDGrowth
	}
	resources.HeapGrowthBytes = uint64Delta(lastRuntime.HeapAllocBytes, firstRuntime.HeapAllocBytes)
	resources.GoroutineGrowth = lastRuntime.Goroutines - firstRuntime.Goroutines
	return nil
}

func extractPeakDescriptorSample(record observability.PerformanceRecord, phase string) *peakDescriptorSample {
	if record.Runtime == nil {
		return nil
	}
	allowedClasses := make(map[string]struct{}, len(descriptors.FDClassNames()))
	for _, name := range descriptors.FDClassNames() {
		allowedClasses[name] = struct{}{}
	}
	gauges := record.Runtime.Gauges
	sample := &peakDescriptorSample{
		Time:          record.Time.UTC(),
		ProcessFDs:    int(gauges["process_fds"]),
		Unmanaged:     gauges["descriptor_unmanaged"],
		Goroutines:    record.Runtime.Goroutines,
		WorkloadPhase: phase,
	}
	for k, v := range gauges {
		if v <= 0 {
			continue
		}
		switch {
		case strings.HasPrefix(k, "process_fd_class_"):
			cls := strings.TrimPrefix(k, "process_fd_class_")
			if _, ok := allowedClasses[cls]; ok {
				if sample.FDClasses == nil {
					sample.FDClasses = make(map[string]int)
				}
				sample.FDClasses[cls] = int(v)
			}
		case strings.HasPrefix(k, "descriptor_reserved_"):
			cls := strings.TrimPrefix(k, "descriptor_reserved_")
			if isBoundedGaugeToken(cls) {
				if sample.Reserved == nil {
					sample.Reserved = make(map[string]int64)
				}
				sample.Reserved[cls] = v
			}
		case strings.HasPrefix(k, "active_op_"):
			op := strings.TrimPrefix(k, "active_op_")
			if isBoundedGaugeToken(op) {
				if sample.ActiveOperations == nil {
					sample.ActiveOperations = make(map[string]int64)
				}
				sample.ActiveOperations[op] = v
			}
		}
	}
	return sample
}

func isBoundedGaugeToken(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
