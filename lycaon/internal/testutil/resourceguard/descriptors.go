package resourceguard

import (
	"github.com/lycaon/lycaon/internal/descriptors"
	"testing"
)

func DescriptorCount(t testing.TB) int {
	t.Helper()
	sample := descriptors.ObserveNative()
	if !sample.Available {
		t.Fatal("process handle sample unavailable")
	}
	return sample.Count
}
