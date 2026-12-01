package testutil

import (
	"github.com/lycaon/lycaon/internal/descriptors"
	"testing"
)

func DescriptorCount(t testing.TB) int {
	t.Helper()
	n, ok := descriptors.Measure()
	if !ok {
		t.Fatal("process handle sample unavailable")
	}
	return n
}
