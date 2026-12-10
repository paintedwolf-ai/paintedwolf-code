package inference

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// For every declared backend × every declared device kind × each memory
// domain, an inventory decodes exactly when the kind is the one the backend
// drives and a host-memory device reports unified memory.
func TestInventoryAdmitsDeclaredBackendDevicePairs(t *testing.T) {
	for backend, driven := range inventoryBackends {
		for kind, traits := range deviceKinds {
			for _, unified := range []bool{false, true} {
				device := PhysicalDevice{Kind: kind}
				if traits.addressed {
					device.Address = "0000:03:00.0"
				}
				raw, err := json.Marshal(Inventory{Protocol: 1, Backend: backend, Devices: []DeviceFacts{{
					PhysicalDevice: device, Name: "device", UnifiedMemory: unified, TotalBytes: 8 << 30, RecommendedBytes: 6 << 30,
				}}})
				testutil.FailErr(t, "json.Marshal failed", err)
				_, err = DecodeInventory(raw)
				want := kind == driven && (!traits.hostMemory || unified)
				if (err == nil) != want {
					t.Errorf("backend %s, kind %s, unified %t: err %v, want admitted %t", backend, kind, unified, err, want)
				}
			}
		}
	}
	if _, err := (PhysicalDevice{Kind: "undeclared"}).key(); err == nil {
		t.Error("an undeclared device kind must have no identity")
	}
}
