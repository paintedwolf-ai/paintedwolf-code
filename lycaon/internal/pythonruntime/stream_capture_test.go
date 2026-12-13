package pythonruntime

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type testConsumerClosedErr struct{}

func (testConsumerClosedErr) Error() string        { return "consumer closed" }
func (testConsumerClosedErr) ConsumerClosed() bool { return true }

func TestCappedCaptureBufferBoundsMemory(t *testing.T) {
	b := newCappedCaptureBuffer(8)
	n, err := b.Write([]byte("0123456789abcdef"))
	if err != nil || n != 16 {
		t.Fatalf("Write = (%d, %v), want (16, nil)", n, err)
	}
	if got := b.String(); got != "01234567" {
		t.Fatalf("String() = %q, want %q", got, "01234567")
	}
	n, err = b.Write([]byte("more"))
	if err != nil || n != 4 {
		t.Fatalf("second Write = (%d, %v), want (4, nil)", n, err)
	}
	if got := b.String(); got != "01234567" {
		t.Fatalf("String() after overflow = %q, want %q", got, "01234567")
	}
}

func TestIsStreamClosedPipeClassification(t *testing.T) {
	if !isStreamClosedPipe(io.ErrClosedPipe) {
		t.Fatal("expected io.ErrClosedPipe to classify as closed pipe")
	}
	if !isStreamClosedPipe(testConsumerClosedErr{}) {
		t.Fatal("expected ConsumerClosed error to classify as closed pipe")
	}
	if isStreamClosedPipe(errors.New("other error")) {
		t.Fatal("unexpected closed pipe classification for ordinary error")
	}
}

func TestTrustedBootstrapIncludesMarkdownItStdinPatch(t *testing.T) {
	src, err := TrustedBootstrapSource(BootstrapConfig{
		Mode:         ModeCLI,
		CLI:          "markdown-it",
		ConsoleEntry: "markdown_it.cli.parse:main",
	})
	if err != nil {
		t.Fatalf("TrustedBootstrapSource failed: %v", err)
	}
	if !strings.Contains(src, "_pw_markdown_it_stdin") {
		t.Fatal("expected markdown-it noninteractive stdin patch in trusted bootstrap")
	}
}
