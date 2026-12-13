package observability

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestRuntimeDescriptorsRemainObservableWhenNondumpable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "performance.jsonl")
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRuntimeDescriptorsNondumpableHelper$")
	command.Env = append(os.Environ(), "PW_PERF_DESCRIPTORS_HELPER=1", "LYCAON_PERF_DEBUG=1", "LYCAON_PERF_DEBUG_FILE="+path)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("nondumpable resource helper: %v\n%s", err, output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		testutil.FailErr(t, "read nondumpable process runtime sample", err)
	}
	var record PerformanceRecord
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var candidate PerformanceRecord
		if err := json.Unmarshal([]byte(line), &candidate); err != nil {
			testutil.FailErr(t, "decode nondumpable process performance record", err)
		}
		if candidate.Kind == "runtime" {
			record = candidate
			found = true
			break
		}
	}
	if !found || record.Runtime == nil || record.Runtime.Gauges["process_fds"] <= 0 {
		t.Fatalf("nondumpable process omitted its positive descriptor measurement: %+v", record.Runtime)
	}
	allowed := make(map[string]bool)
	for _, name := range descriptors.FDClassNames() {
		allowed[name] = true
	}
	var classSum int64
	for k, v := range record.Runtime.Gauges {
		if strings.HasPrefix(k, "process_fd_class_") {
			cls := strings.TrimPrefix(k, "process_fd_class_")
			if !allowed[cls] {
				t.Fatalf("unbounded process_fd_class gauge %q", k)
			}
			classSum += v
		}
	}
	if classSum != record.Runtime.Gauges["process_fds"] {
		t.Fatalf("sum(process_fd_class_*) = %d, want process_fds = %d", classSum, record.Runtime.Gauges["process_fds"])
	}
	if record.Runtime.Gauges["active_op_probe.op"] != 1 {
		t.Fatalf("active_op_probe.op = %d, want 1", record.Runtime.Gauges["active_op_probe.op"])
	}
}

func TestRuntimeDescriptorsNondumpableHelper(t *testing.T) {
	if os.Getenv("PW_PERF_DESCRIPTORS_HELPER") != "1" {
		return
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		testutil.FailErr(t, "protect isolated helper memory", err)
	}
	value, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		testutil.FailErr(t, "observe isolated helper memory protection", err)
	}
	if value != 0 {
		t.Fatalf("isolated resource helper dumpability = %d, want 0", value)
	}
	op := StartPerformanceOperation("probe.op", nil)
	RecordRuntimeSample(nil)
	op.End("ok")
	closePerformance()
}

func TestRuntimeDescriptorGaugeCannotBeSuppliedByAnotherSubsystem(t *testing.T) {
	input := map[string]int64{"process_fds": 999999, "db_reader_open": 2}
	actual, observedAt := captureRuntimeGauges(input)
	if observedAt.Unix() != actual["descriptor_sample_unix"] {
		t.Fatalf("record time %v differs from descriptor census time %d", observedAt, actual["descriptor_sample_unix"])
	}
	if actual["process_fds"] <= 0 || actual["process_fds"] == input["process_fds"] || actual["db_reader_open"] != 2 {
		t.Fatalf("runtime gauges did not retain a real process observation: %+v", actual)
	}
	if input["process_fds"] != 999999 {
		t.Fatal("runtime resource capture mutated another subsystem's gauges")
	}
}
