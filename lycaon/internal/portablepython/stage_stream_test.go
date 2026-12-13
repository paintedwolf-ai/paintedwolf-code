package portablepython

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
)

type consumerClosedStubError struct{}

func (consumerClosedStubError) Error() string        { return "consumer closed" }
func (consumerClosedStubError) ConsumerClosed() bool { return true }

func TestStageStreamWriterPreservesBinaryNULIncompleteUTF8AndSplitWrites(t *testing.T) {
	// Raw payload with NUL bytes, high binary bytes, and multi-byte UTF-8 split across writes.
	chunks := [][]byte{
		{0x00, 0xff, 0xfe, 0x00},
		{0xe2, 0x9c},       // first 2 bytes of U+2713 (✓)
		{0x93, 0x00, 0x80}, // final byte of U+2713 + NUL + lone continuation byte
		[]byte("hello\r\nworld\x00end"),
	}
	var want []byte
	for _, c := range chunks {
		want = append(want, c...)
	}

	var sink bytes.Buffer
	w := newStageStreamWriter(&sink, 64)
	for _, c := range chunks {
		n, err := w.Write(c)
		if err != nil || n != len(c) {
			t.Fatalf("Write(%x) = (%d, %v), want (%d, nil)", c, n, err, len(c))
		}
	}

	if !bytes.Equal(sink.Bytes(), want) {
		t.Fatalf("sink bytes mismatch:\n got %x\nwant %x", sink.Bytes(), want)
	}
	if !w.Delivered() || w.Truncated() || w.SinkErr() != nil {
		t.Fatalf("unexpected writer state: delivered=%v truncated=%v err=%v", w.Delivered(), w.Truncated(), w.SinkErr())
	}
}

func TestStageStreamWriterBoundsPreviewMemoryAboveInlineLimit(t *testing.T) {
	const (
		inlineBudget = 4096
		totalBytes   = 80008 // matches the 80,000-letter markdown-it HTML oracle
	)
	sinkHash := sha256.New()
	var sinkCount int64
	w := newStageStreamWriter(countingHashWriter{h: sinkHash, n: &sinkCount}, inlineBudget+1)

	srcHash := sha256.New()
	chunk := bytes.Repeat([]byte("a"), 137) // odd chunk size
	written := 0
	for written < totalBytes {
		rem := totalBytes - written
		b := chunk
		if len(b) > rem {
			b = b[:rem]
		}
		_, _ = srcHash.Write(b)
		n, err := w.Write(b)
		if err != nil || n != len(b) {
			t.Fatalf("Write failed at offset %d: n=%d err=%v", written, n, err)
		}
		written += n
	}

	if sinkCount != totalBytes {
		t.Fatalf("sink received %d bytes, want %d", sinkCount, totalBytes)
	}
	if !bytes.Equal(sinkHash.Sum(nil), srcHash.Sum(nil)) {
		t.Fatal("sink SHA-256 mismatch against written stream")
	}
	if !w.Delivered() || w.SinkErr() != nil {
		t.Fatalf("expected Delivered=true SinkErr=nil, got delivered=%v err=%v", w.Delivered(), w.SinkErr())
	}
	if !w.Truncated() {
		t.Fatal("expected preview Truncated=true above inline budget")
	}
	if got := len(w.PreviewString()); got != inlineBudget+1 {
		t.Fatalf("preview length = %d, want bounded %d", got, inlineBudget+1)
	}
}

func TestStageStreamWriterBackpressureAndConsumerClosure(t *testing.T) {
	pr, pw := io.Pipe()
	w := newStageStreamWriter(pw, 128)

	errCh := make(chan error, 1)
	go func() {
		defer pw.Close()
		for range 100 {
			if _, err := w.Write([]byte("line\n")); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	// Read only the first 5 bytes ("line\n") and close like `head -n 1`.
	buf := make([]byte, 5)
	if _, err := io.ReadFull(pr, buf); err != nil {
		t.Fatalf("ReadFull failed: %v", err)
	}
	if string(buf) != "line\n" {
		t.Fatalf("got %q, want %q", string(buf), "line\\n")
	}
	_ = pr.CloseWithError(consumerClosedStubError{})

	writeErr := <-errCh
	var cc interface{ ConsumerClosed() bool }
	if !errors.As(writeErr, &cc) || !cc.ConsumerClosed() {
		t.Fatalf("expected consumer closed error, got %v", writeErr)
	}
	if w.Delivered() {
		t.Fatal("expected Delivered=false after consumer closure error")
	}
	if !errors.Is(w.SinkErr(), writeErr) {
		t.Fatalf("expected SinkErr to preserve exact error %v, got %v", writeErr, w.SinkErr())
	}
}

type countingHashWriter struct {
	h io.Writer
	n *int64
}

func (c countingHashWriter) Write(p []byte) (int, error) {
	n, err := c.h.Write(p)
	*c.n += int64(n)
	return n, err
}
