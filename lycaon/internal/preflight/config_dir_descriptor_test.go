package preflight

import (
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConfigDirProbeReportsDescriptorAndCatalogCapacity(t *testing.T) {
	dir := t.TempDir()
	oldMarker := filepath.Join(dir, ".preflight-write-check")
	testutil.FailErr(t, "create pre-existing file with the old probe name", os.WriteFile(oldMarker, []byte("retained"), 0o600))
	controller := descriptors.Process()
	old := controller.Snapshot().Spill
	t.Cleanup(func() { controller.ObserveCatalogBytes(old.Allocated, old.Reserved, old.Reusable, old.Ceiling) })
	controller.ObserveCatalogBytes(128, 16, 32, 512)

	env := DefaultEnv(dir, nil, nil, nil, nil, nil)
	results, status := NewRegistry(configDirProbe{}).Run(t.Context(), env)
	result := results[0]
	if status != StatusOK || result.ID != "config_dir" || result.Code != "" {
		t.Fatalf("writable config directory status = %s, probe = %+v", status, result)
	}
	sample := controller.Snapshot()
	want := map[string]string{
		"descriptor_sample_available":   strconv.FormatBool(sample.Sampled),
		"descriptor_policy_capacity":    strconv.Itoa(sample.Capacity),
		"descriptor_reserved":           strconv.Itoa(sample.Reserved),
		"descriptor_pressure":           strconv.FormatBool(sample.Pressure),
		"catalog_spill_allocated_bytes": "128",
		"catalog_spill_reserved_bytes":  "16",
		"catalog_spill_reusable_bytes":  "32",
		"catalog_spill_capacity_bytes":  "512",
		"catalog_spill_pressure":        strconv.FormatBool(sample.Spill.Pressure),
	}
	if sample.Sampled {
		want["descriptor_measured"] = strconv.Itoa(sample.Measured)
		want["descriptor_sample_time"] = sample.SampleTime.UTC().Format(time.RFC3339Nano)
	}
	if !maps.Equal(result.Detail, want) {
		t.Fatalf("config directory diagnostic fields = %v, want %v", result.Detail, want)
	}

	data, err := os.ReadFile(oldMarker)
	testutil.FailErr(t, "read the existing file after preflight", err)
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "list the probed configuration directory", err)
	if string(data) != "retained" || len(entries) != 1 {
		t.Fatalf("writability check changed the pre-existing file or left temporary files: bytes=%q entries=%v", data, entries)
	}
}
