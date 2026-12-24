package protectedpath

import "testing"

// The classifier runs for every file the index walks.
func TestCredentialClassificationStaysCheap(t *testing.T) {
	// Normalization and one shared segmentation each allocate for this path.
	if allocs := testing.AllocsPerRun(100, func() { IsCredentialFile("packages/service/.env") }); allocs > 2 {
		t.Fatalf("credential classification allocations = %v, want at most two", allocs)
	}
}

func BenchmarkIsCredentialFile(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !IsCredentialFile("packages/service/.env") {
			b.Fatal("credential path was not classified")
		}
	}
}
