package bgprocess

import "testing"

// testBuffer is a job's buffer in a session of its own.
func testBuffer(maxBytes int) *RingBuffer {
	return newRingBuffer(maxBytes, &outputSequence{}, monotonic)
}

func TestRingBufferReadPageAdvancesOnlyReturnedBytes(t *testing.T) {
	buf := testBuffer(1024)
	buf.Append("stdout", []byte("012345"))
	buf.Append("stdout", []byte("世界"))

	first, next, available, evicted := buf.ReadPage(0, 7)
	if first != "012345" || next != 6 || available != 12 || evicted != 0 {
		t.Fatalf("first page = %q next=%d available=%d evicted=%d", first, next, available, evicted)
	}
	second, next, available, evicted := buf.ReadPage(next, 7)
	if second != "世界" || next != 12 || available != 12 || evicted != 0 {
		t.Fatalf("second page = %q next=%d available=%d evicted=%d", second, next, available, evicted)
	}
}

func TestRingBufferReadPageReportsExactEvictionGap(t *testing.T) {
	buf := testBuffer(5)
	buf.Append("stdout", []byte("abc"))
	buf.Append("stdout", []byte("def"))
	// Once screening has seen the window, the next append releases the overflow.
	buf.markScreened(buf.NextCursor(), 0)
	buf.Append("stdout", []byte("g"))

	text, next, available, evicted := buf.ReadPage(0, 5)
	if text != "defg" || next != 7 || available != 7 || evicted != 3 {
		t.Fatalf("page = %q next=%d available=%d evicted=%d", text, next, available, evicted)
	}
}

func TestRingBufferTruncation(t *testing.T) {
	buf := testBuffer(16)
	buf.Append("stdout", []byte("0123456789abcdef"))
	buf.Append("stdout", []byte("extra"))
	if _, _, truncated := buf.ReadSince(0); truncated {
		t.Fatal("dropped output that screening has not seen")
	}
	buf.markScreened(buf.NextCursor(), 0)
	buf.Append("stdout", []byte("!"))
	_, _, truncated := buf.ReadSince(0)
	if !truncated {
		t.Fatal("expected truncated flag after ring overflow")
	}
}

// TestRingBufferRenderNamesEachStreamRunOnce keeps adjacent chunks joined.
func TestRingBufferRenderNamesEachStreamRunOnce(t *testing.T) {
	buf := testBuffer(1 << 20)
	buf.Append("stdout", []byte("first"))
	buf.Append("stdout", []byte("second"))
	buf.Append("stderr", []byte("third"))
	got := buf.Render()
	want := "stdout: firstsecond\nstderr: third"
	if got != want {
		t.Fatalf("render = %q want %q", got, want)
	}
}
