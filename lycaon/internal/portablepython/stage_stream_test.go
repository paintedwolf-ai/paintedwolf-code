package portablepython

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

type consumerClosedStubError struct{}

func (consumerClosedStubError) Error() string        { return "consumer closed" }
func (consumerClosedStubError) ConsumerClosed() bool { return true }

func TestStageStreamWriterPreservesBinaryNULIncompleteUTF8AndSplitWrites(t *testing.T) {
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
	w := newStageStreamWriter(&sink, 64, nil)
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
		retentionLimit = 4096
		totalBytes     = 80008 // matches the 80,000-letter markdown-it HTML oracle
	)
	sinkHash := sha256.New()
	var sinkCount int64
	w := newStageStreamWriter(countingHashWriter{h: sinkHash, n: &sinkCount}, retentionLimit, nil)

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
		t.Fatal("expected Truncated=true above retention limit")
	}
	if got := len(w.PreviewString()); got != retentionLimit {
		t.Fatalf("screened retained length = %d, want bounded %d", got, retentionLimit)
	}
}

func TestStageStreamWriterBackpressureAndConsumerClosure(t *testing.T) {
	pr, pw := io.Pipe()
	w := newStageStreamWriter(pw, 128, nil)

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

type failingPrefixWriter struct {
	err error
}

func (f failingPrefixWriter) Write(p []byte) (int, error) {
	return min(len(p), 2), f.err
}

func TestDeliverFastPathStreamsMarksUsedOnPartialWriteError(t *testing.T) {
	boom := errors.New("broken pipe")
	resp := &ToolResponse{Stdout: "hello", Stderr: "warn"}
	deliverFastPathStreams(ToolRequest{
		StageStreams: StageStreams{
			Stdout: failingPrefixWriter{err: boom},
			Stderr: failingPrefixWriter{err: boom},
		},
	}, resp)
	if !resp.StageStdoutUsed || !resp.StageStderrUsed {
		t.Fatalf("expected Used=true on both sinks after partial write error, got %+v", resp)
	}
	if resp.StageStdoutDelivered || resp.StageStderrDelivered {
		t.Fatalf("expected Delivered=false after partial write error, got %+v", resp)
	}
	if !errors.Is(resp.StageStdoutErr, boom) || !errors.Is(resp.StageStderrErr, boom) {
		t.Fatalf("expected sink errors preserved, got stdout=%v stderr=%v", resp.StageStdoutErr, resp.StageStderrErr)
	}
}

type replaceSecretScreener struct{ secrets []string }

func (s replaceSecretScreener) ScreenText(in string) (string, int) {
	out := in
	total := 0
	for _, sec := range s.secrets {
		if n := strings.Count(out, sec); n > 0 {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
			total += n
		}
	}
	return out, total
}

func TestStageStreamSecretsScreenedInPreviewAndRetainedStore(t *testing.T) {
	const (
		inlineBudget   = 64
		retentionLimit = 256 * 1024
	)
	secret := "sk-live-secret-999999"
	scr := replaceSecretScreener{secrets: []string{secret}}
	retained := pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{
		Screener:         scr,
		MaxArtifactBytes: retentionLimit,
	})
	svc := &Service{
		screener:      scr,
		retainedStore: retained,
		inlineBudget:  inlineBudget,
	}

	// Secret spans the 64-byte inline cutoff across split writes, with a distinct
	// 80,008-byte tail within retentionLimit.
	var stageSink bytes.Buffer
	w := newStageStreamWriter(&stageSink, retentionLimit, scr)
	prefix := strings.Repeat("a", 56)
	splitLeft := secret[:10]
	splitRight := secret[10:]
	middle := strings.Repeat("b", 79900)
	distinctTail := "-DISTINCT-TAIL-MARKER</p>\n"
	for _, chunk := range []string{prefix + splitLeft, splitRight + middle, distinctTail} {
		if _, err := io.WriteString(w, chunk); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}
	wantRaw := prefix + secret + middle + distinctTail
	if stageSink.String() != wantRaw {
		t.Fatalf("raw stage sink length=%d, want %d (exact unmodified bytes)", stageSink.Len(), len(wantRaw))
	}

	w.Finish()
	resp := &ToolResponse{
		ExecutionID:          "exec-secret-screen",
		Stdout:               w.PreviewString(),
		RedactedCount:        w.RedactedCount(),
		StdoutTruncated:      w.Truncated(),
		StageStdoutUsed:      w.Used(),
		StageStdoutDelivered: w.Delivered(),
	}
	scope := pythonevidence.ViewerScope{Role: pythonevidence.RoleCoordinator, SessionID: "sess-1", Actor: "agent", View: "workspace"}
	svc.screenResponseOutput(context.Background(), ToolRequest{InlineBudgetBytes: inlineBudget}, resp, scope, "stage-1", scr, nil)

	for _, frag := range []string{secret, "sk-live-", "secret-999999"} {
		if strings.Contains(resp.Stdout, frag) {
			t.Fatalf("model-facing preview leaked secret fragment %q: %q", frag, resp.Stdout)
		}
	}
	if len(resp.Stdout) != inlineBudget {
		t.Fatalf("model preview length = %d, want %d", len(resp.Stdout), inlineBudget)
	}
	if !resp.StdoutTruncated || resp.RedactedCount == 0 || resp.RetainedStdoutArtifactID == "" {
		t.Fatalf("expected truncated+redacted+retained preview, got truncated=%v redacted=%d artifact=%q",
			resp.StdoutTruncated, resp.RedactedCount, resp.RetainedStdoutArtifactID)
	}

	retainedArtifact, err := retained.Get(context.Background(), scope, resp.RetainedStdoutArtifactID)
	if err != nil {
		t.Fatalf("read retained artifact: %v", err)
	}
	retainedText := string(retainedArtifact.Data)
	for _, frag := range []string{secret, "sk-live-", "secret-999999"} {
		if strings.Contains(retainedText, frag) {
			t.Fatalf("retained artifact leaked secret fragment %q", frag)
		}
	}
	if !strings.HasSuffix(retainedText, distinctTail) {
		t.Fatalf("retained artifact lost distinct tail beyond inline cutoff (len=%d)", len(retainedText))
	}
}

func TestStageStreamLongMaxSecretSpanningRetentionBoundaryWithShorteningPrefix(t *testing.T) {
	const (
		inlineBudget   = 128
		retentionLimit = 128 * 1024
	)
	// Earlier long secret (32 KiB) redacts down to "[REDACTED]", shortening the
	// prefix by ~32 KiB and pulling a second MaxSecretBytes (64 KiB) protected
	// value across the retention boundary!
	earlySecret := "EARLY-" + strings.Repeat("E", 32*1024-12) + "-END01"
	boundarySecret := "BOUNDARY-" + strings.Repeat("B", secretmatch.MaxSecretBytes-16) + "-END02!"
	if len(boundarySecret) != secretmatch.MaxSecretBytes {
		t.Fatalf("boundarySecret length = %d, want %d", len(boundarySecret), secretmatch.MaxSecretBytes)
	}
	scr := replaceSecretScreener{secrets: []string{earlySecret, boundarySecret}}
	retained := pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{
		Screener:         scr,
		MaxArtifactBytes: retentionLimit,
	})
	svc := &Service{
		screener:      scr,
		retainedStore: retained,
		inlineBudget:  inlineBudget,
	}

	var stageSink bytes.Buffer
	w := newStageStreamWriter(&stageSink, retentionLimit, scr)
	// Write in split chunks spanning both the 2*MaxSecretBytes sliding window and retentionLimit.
	full := strings.Repeat("p", 16*1024) + earlySecret + strings.Repeat("m", 100*1024) + boundarySecret + strings.Repeat("t", 64*1024)
	for off := 0; off < len(full); off += 7919 {
		end := min(off+7919, len(full))
		if _, err := io.WriteString(w, full[off:end]); err != nil {
			t.Fatalf("Write failed at %d: %v", off, err)
		}
	}
	// Raw stage sink receives every exact byte independently.
	if stageSink.Len() != len(full) || stageSink.String() != full {
		t.Fatalf("raw stage sink mismatch: len=%d want=%d", stageSink.Len(), len(full))
	}

	w.Finish()
	resp := &ToolResponse{
		ExecutionID:          "exec-long-boundary-secret",
		Stdout:               w.PreviewString(),
		RedactedCount:        w.RedactedCount(),
		StdoutTruncated:      w.Truncated(),
		StageStdoutUsed:      w.Used(),
		StageStdoutDelivered: w.Delivered(),
	}
	scope := pythonevidence.ViewerScope{Role: pythonevidence.RoleCoordinator, SessionID: "sess-1", Actor: "agent", View: "workspace"}
	svc.screenResponseOutput(context.Background(), ToolRequest{InlineBudgetBytes: inlineBudget}, resp, scope, "stage-1", scr, nil)

	retainedArtifact, err := retained.Get(context.Background(), scope, resp.RetainedStdoutArtifactID)
	if err != nil {
		t.Fatalf("read retained artifact: %v", err)
	}
	retainedText := string(retainedArtifact.Data)
	for _, forbidden := range []string{"EARLY-", "-END01", "BOUNDARY-", "-END02!", strings.Repeat("B", 64)} {
		if strings.Contains(resp.Stdout, forbidden) {
			t.Fatalf("model preview leaked fragment %q", forbidden)
		}
		if strings.Contains(retainedText, forbidden) {
			t.Fatalf("retained artifact leaked fragment %q", forbidden)
		}
	}
	if len(retainedText) != retentionLimit {
		t.Fatalf("retained artifact length = %d, want exact retentionLimit %d", len(retainedText), retentionLimit)
	}
	if !resp.StdoutTruncated || resp.RedactedCount < 2 {
		t.Fatalf("expected truncated with >=2 redactions, got truncated=%v redacted=%d", resp.StdoutTruncated, resp.RedactedCount)
	}
}

func TestSingleStageSinkKeepsUnattachedStreamBounded(t *testing.T) {
	var buf bytes.Buffer
	latch := pythonruntime.NewStopLatch(func() {})
	bounded := pythonruntime.NewSealedWriter(&buf, latch, 16)
	if _, err := bounded.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatalf("write within cap failed: %v", err)
	}
	if _, err := bounded.Write([]byte("overflow")); !errors.Is(err, pythonruntime.ErrOutputLimitExceeded) {
		t.Fatalf("expected ErrOutputLimitExceeded on unattached stream overflow, got %v", err)
	}
	if !latch.Stopped() || latch.Stop().Code != pythonruntime.StopOutputLimitExceeded {
		t.Fatalf("expected StopOutputLimitExceeded latched, got %+v", latch.Stop())
	}
}
