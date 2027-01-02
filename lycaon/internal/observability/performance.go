package observability

import (
	"context"
	"github.com/lycaon/lycaon/internal/descriptors"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/workcount"
)

const (
	performanceQueueSize    = 2048
	performanceSamplePeriod = time.Second
)

// PerformanceEnabled reports whether metadata-only performance capture is active.
func PerformanceEnabled() bool {
	return debugpaths.Enabled(debugpaths.KindPerformance)
}

// PerformancePhase is one named interval within an operation.
type PerformancePhase struct {
	Name       string `json:"name"`
	DurationUS int64  `json:"duration_us"`
}

// PerformanceRecordKind names what one performance.jsonl record measures.
type PerformanceRecordKind string

const (
	PerformanceRecordOperation PerformanceRecordKind = "operation"
	PerformanceRecordCapture   PerformanceRecordKind = "capture"
	PerformanceRecordWork      PerformanceRecordKind = "work"
	PerformanceRecordRuntime   PerformanceRecordKind = "runtime"
)

// PerformanceRecord is one operation or runtime sample in performance.jsonl.
// Dimensions contain bounded identities and workload shape, never payloads.
type PerformanceRecord struct {
	Time       time.Time             `json:"ts"`
	Kind       PerformanceRecordKind `json:"kind"`
	Operation  string                `json:"operation,omitempty"`
	Outcome    string                `json:"outcome,omitempty"`
	DurationUS int64                 `json:"duration_us,omitempty"`
	Phases     []PerformancePhase    `json:"phases,omitempty"`
	Dimensions map[string]string     `json:"dimensions,omitempty"`
	Runtime    *RuntimeSample        `json:"runtime,omitempty"`
	// Work counts what an operation did; kind "work" records carry only counts.
	Work map[string]int64 `json:"work,omitempty"`
}

// RuntimeSample captures process-local resources plus optional subsystem gauges.
// RSS is sampled by the external performance harness because Go does not expose
// portable current-resident memory.
type RuntimeSample struct {
	HeapAllocBytes  uint64           `json:"heap_alloc_bytes"`
	HeapInUseBytes  uint64           `json:"heap_in_use_bytes"`
	HeapObjects     uint64           `json:"heap_objects"`
	StackInUseBytes uint64           `json:"stack_in_use_bytes"`
	Goroutines      int              `json:"goroutines"`
	GCCount         uint32           `json:"gc_count"`
	GCPauseTotalNS  uint64           `json:"gc_pause_total_ns"`
	Gauges          map[string]int64 `json:"gauges,omitempty"`
	RecordsDropped  uint64           `json:"records_dropped,omitempty"`
}

type performanceCapture struct {
	log       *jsonlDebugLog
	records   chan PerformanceRecord
	done      chan struct{}
	mu        sync.RWMutex
	closed    atomic.Bool
	dropped   atomic.Uint64
	activeMu  sync.Mutex
	activeOps map[string]int64
}

var (
	performanceOnce sync.Once
	performanceLog  *performanceCapture
)

func activePerformanceCapture() *performanceCapture {
	performanceOnce.Do(func() {
		if !PerformanceEnabled() {
			return
		}
		if err := ensurePerformancePath(); err != nil {
			slog.Warn("performance capture disabled", "err", err)
			return
		}
		log, err := openJSONLDebugLog(debugpaths.KindPerformance)
		if err != nil {
			slog.Warn("performance capture disabled", "err", err)
			return
		}
		capture := &performanceCapture{
			log: log, records: make(chan PerformanceRecord, performanceQueueSize), done: make(chan struct{}),
		}
		performanceLog = capture
		go capture.writeLoop()
		slog.Info("performance capture enabled", "path", log.path)
	})
	return performanceLog
}

// ensurePerformancePath establishes the capture directory: the first measured
// operation starts before the serve logger does.
func ensurePerformancePath() error {
	if debugpaths.FilePath(debugpaths.KindPerformance) != "" {
		return nil
	}
	_, err := debugpaths.EnsureSessionDir()
	return err
}

func (c *performanceCapture) writeLoop() {
	defer close(c.done)
	for record := range c.records {
		c.log.write(record)
	}
	if dropped := c.dropped.Load(); dropped > 0 {
		c.log.write(PerformanceRecord{
			Time: time.Now().UTC(), Kind: PerformanceRecordCapture, Outcome: "dropped",
			Runtime: &RuntimeSample{RecordsDropped: dropped},
		})
	}
}

func (c *performanceCapture) record(record PerformanceRecord) {
	if c == nil {
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed.Load() {
		return
	}
	select {
	case c.records <- record:
	default:
		c.dropped.Add(1)
	}
}

func (c *performanceCapture) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.closed.CompareAndSwap(false, true) {
		c.mu.Unlock()
		return
	}
	close(c.records)
	c.mu.Unlock()
	<-c.done
	c.log.close()
}

// PerformanceOperation measures one domain operation with optional phases.
type PerformanceOperation struct {
	capture    *performanceCapture
	name       string
	started    time.Time
	last       time.Time
	dimensions map[string]string
	phases     []PerformancePhase
	ended      bool
}

func (c *performanceCapture) addActiveOp(name string, delta int64) {
	if c == nil || name == "" {
		return
	}
	c.activeMu.Lock()
	defer c.activeMu.Unlock()
	if c.activeOps == nil {
		c.activeOps = make(map[string]int64)
	}
	if _, exists := c.activeOps[name]; !exists && len(c.activeOps) >= 64 {
		return
	}
	next := c.activeOps[name] + delta
	if next <= 0 {
		delete(c.activeOps, name)
		return
	}
	c.activeOps[name] = next
}

func (c *performanceCapture) activeOpsSnapshot() map[string]int64 {
	if c == nil {
		return nil
	}
	c.activeMu.Lock()
	defer c.activeMu.Unlock()
	if len(c.activeOps) == 0 {
		return nil
	}
	out := make(map[string]int64, len(c.activeOps))
	for name, count := range c.activeOps {
		if count > 0 {
			out[name] = count
		}
	}
	return out
}

// StartPerformanceOperation begins a performance record. The disabled path
// performs no allocation and returns nil.
func StartPerformanceOperation(name string, dimensions map[string]string) *PerformanceOperation {
	capture := activePerformanceCapture()
	if capture == nil {
		return nil
	}
	capture.addActiveOp(name, 1)
	now := time.Now()
	return &PerformanceOperation{
		capture: capture, name: name, started: now, last: now,
		dimensions: cloneDimensions(dimensions),
	}
}

// Mark closes the current phase and starts the next one.
func (o *PerformanceOperation) Mark(name string) {
	if o == nil || o.ended {
		return
	}
	now := time.Now()
	o.phases = append(o.phases, PerformancePhase{Name: name, DurationUS: now.Sub(o.last).Microseconds()})
	o.last = now
}

// SetDimension adds or replaces one bounded operation dimension.
func (o *PerformanceOperation) SetDimension(name, value string) {
	if o == nil || o.ended {
		return
	}
	if o.dimensions == nil {
		o.dimensions = make(map[string]string)
	}
	o.dimensions[name] = value
}

// End records the operation. Outcome should be a bounded state such as ok,
// rejected, canceled, or error.
func (o *PerformanceOperation) End(outcome string) {
	if o == nil || o.ended {
		return
	}
	o.ended = true
	o.capture.addActiveOp(o.name, -1)
	finished := time.Now()
	o.capture.record(PerformanceRecord{
		Time: finished.UTC(), Kind: PerformanceRecordOperation, Operation: o.name, Outcome: outcome,
		DurationUS: finished.Sub(o.started).Microseconds(), Phases: o.phases, Dimensions: o.dimensions,
	})
}

func cloneDimensions(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// RecordWork writes the counted work of one completed operation.
func RecordWork(operation string, work map[string]int64) {
	activePerformanceCapture().record(PerformanceRecord{
		Time: time.Now().UTC(), Kind: PerformanceRecordWork, Operation: operation, Work: work,
	})
}

// RecordRuntimeSample writes one resource snapshot.
func RecordRuntimeSample(gauges map[string]int64) {
	capture := activePerformanceCapture()
	if capture == nil {
		return
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	measured, observedAt := captureRuntimeGauges(gauges)
	capture.record(PerformanceRecord{
		Time: observedAt.UTC(), Kind: PerformanceRecordRuntime,
		Runtime: &RuntimeSample{
			HeapAllocBytes: mem.HeapAlloc, HeapInUseBytes: mem.HeapInuse,
			HeapObjects: mem.HeapObjects, StackInUseBytes: mem.StackInuse,
			Goroutines: runtime.NumGoroutine(), GCCount: mem.NumGC,
			GCPauseTotalNS: mem.PauseTotalNs, Gauges: measured,
		},
	})
}

func captureRuntimeGauges(in map[string]int64) (map[string]int64, time.Time) {
	out := make(map[string]int64, len(in))
	for key, value := range in {
		out[key] = value
	}
	state, classes, admission := descriptors.Process().PerformanceSnapshot()
	if descriptors.ClassifiedDescriptorCapture && admission.Sampled {
		out["admission_fds"] = int64(admission.Measured)
		out["admission_fd_sample_unix_nano"] = admission.SampleTime.UnixNano()
	}
	gauge := descriptors.ProcessHandleGauge
	out[gauge] = -1
	if state.Sampled {
		out[gauge] = int64(state.Measured)
	}
	out["descriptor_reserved"] = int64(state.Reserved)
	out["descriptor_identified"] = int64(state.Identified)
	out["descriptor_capacity"] = int64(state.Capacity)
	out["descriptor_unmanaged"] = int64(state.Unmanaged)
	out["descriptor_sample_unix"] = state.SampleTime.Unix()
	for class, count := range state.ByClass {
		out["descriptor_reserved_"+descriptors.Class(class).String()] = int64(count)
	}
	for class, count := range classes {
		if count > 0 {
			out["process_fd_class_"+descriptors.FDClass(class).String()] = int64(count)
		}
	}
	for op, count := range activePerformanceCapture().activeOpsSnapshot() {
		out["active_op_"+op] = count
	}
	out["catalog_spill_allocated_bytes"] = state.Spill.Allocated
	out["catalog_spill_reserved_bytes"] = state.Spill.Reserved
	out["catalog_spill_reusable_bytes"] = state.Spill.Reusable
	out["catalog_spill_capacity_bytes"] = state.Spill.Ceiling
	if descriptors.ClassifiedDescriptorCapture {
		return out, state.SampleTime
	}
	return out, time.Now()
}

// StartRuntimeSampler records resources until ctx or the returned function stops it.
func StartRuntimeSampler(ctx context.Context, provider func() map[string]int64) func() {
	if activePerformanceCapture() == nil {
		return func() {}
	}
	sampleCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	RecordRuntimeSample(runtimeGauges(provider))
	go func() {
		defer close(done)
		ticker := time.NewTicker(performanceSamplePeriod)
		defer ticker.Stop()
		tick := workcount.StartPeriodic("observability.StartRuntimeSampler", performanceSamplePeriod)
		defer tick.Stop()
		for {
			select {
			case <-sampleCtx.Done():
				RecordRuntimeSample(runtimeGauges(provider))
				return
			case <-ticker.C:
				tick.Wake()
				RecordRuntimeSample(runtimeGauges(provider))
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func runtimeGauges(provider func() map[string]int64) map[string]int64 {
	if provider == nil {
		return nil
	}
	return provider()
}

func closePerformance() {
	performanceLog.close()
	performanceOnce = sync.Once{}
	performanceLog = nil
}
