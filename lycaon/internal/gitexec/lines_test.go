package gitexec

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/exec"
)

func TestLineWriterStreamsChunksCRLFAndTrailingLine(t *testing.T) {
	t.Parallel()
	var got []string
	w := NewLineWriter(func(line []byte) error {
		got = append(got, string(line))
		return nil
	})
	for _, chunk := range []string{"alpha", "\r\nbet", "a\ngamma"} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write(%q) error = %v", chunk, err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	if w.Err() != nil {
		t.Fatalf("Err() = %v, want nil", w.Err())
	}
	want := []string{"alpha", "beta", "gamma"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

func TestLineWriterReportsConsumerAndLengthErrors(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("stop")
	w := NewLineWriter(func(line []byte) error {
		return sentinel
	})
	_, _ = w.Write([]byte("one\ntwo\n"))
	if !errors.Is(w.Flush(), sentinel) {
		t.Fatalf("Flush() = %v, want %v", w.Flush(), sentinel)
	}

	tooLong := NewLineWriter(func([]byte) error { return nil })
	_, _ = tooLong.Write(bytes.Repeat([]byte("a"), MaxLineBytes+1))
	if tooLong.Err() == nil {
		t.Fatal("expected error for line exceeding MaxLineBytes")
	}

	nilConsumer := NewLineWriter(nil)
	_, _ = nilConsumer.Write([]byte("line\n"))
	if nilConsumer.Err() == nil {
		t.Fatal("expected error for nil consumer")
	}
}

func TestRunReturnsTypedOutputTruncatedErrorAndRunLinesStreamsPastLimit(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	if out, code, err := Run(t.Context(), repo, []string{"init", "--bare", "-q"}, Opts{Profile: ProfileHermetic}); err != nil || code != 0 {
		t.Fatalf("git init failed (code %d, err %v): %s", code, err, string(out))
	}

	var stream bytes.Buffer
	stream.WriteString("commit refs/heads/main\nmark :1\ncommitter Test <test@example.com> 1700000000 +0000\ndata 4\ninit\n")
	for i := range 200 {
		body := fmt.Sprintf("v-%03d\n", i)
		fmt.Fprintf(&stream, "M 100644 inline f/%03d\ndata %d\n%s\n", i, len(body), body)
	}
	stream.WriteString("done\n")
	if out, code, err := Run(t.Context(), repo, []string{"fast-import", "--quiet"}, Opts{Profile: ProfileHermetic, Input: stream.Bytes()}); err != nil || code != 0 {
		t.Fatalf("git fast-import failed (code %d, err %v): %s", code, err, string(out))
	}

	// Buffered Run with a tight MaxOutput returns a typed OutputTruncatedError.
	_, _, err := Run(t.Context(), repo, []string{"rev-list", "--objects", "refs/heads/main"}, Opts{
		Profile:   ProfileHermetic,
		MaxOutput: 256,
	})
	if !IsOutputTruncated(err) {
		t.Fatalf("Run error = %v, want IsOutputTruncated", err)
	}
	if !errors.Is(err, ErrOutputTruncated) || !errors.Is(err, exec.ErrOutputTruncated) {
		t.Fatalf("Run error = %v, want both gitexec.ErrOutputTruncated and exec.ErrOutputTruncated", err)
	}
	var truncErr *OutputTruncatedError
	if !errors.As(err, &truncErr) || truncErr.Limit != 256 {
		t.Fatalf("OutputTruncatedError = %#v, want Limit=256", truncErr)
	}
	if !strings.Contains(truncErr.Error(), "256") {
		t.Fatalf("Error() = %q, want limit in message", truncErr.Error())
	}

	// RunLines streams the exact same output with a tiny MaxOutput (stderr only) without truncation.
	var count int
	diag, code, err := RunLines(t.Context(), repo, []string{"rev-list", "--objects", "refs/heads/main"}, Opts{
		Profile:   ProfileHermetic,
		MaxOutput: 256,
	}, func(line []byte) error {
		if len(bytes.TrimSpace(line)) > 0 {
			count++
		}
		return nil
	})
	if err != nil || code != 0 {
		t.Fatalf("RunLines failed (code %d, err %v): %s", code, err, string(diag))
	}
	if count < 200 {
		t.Fatalf("RunLines count = %d, want >= 200", count)
	}

	if _, _, err := RunLines(t.Context(), repo, []string{"rev-parse", "HEAD"}, Opts{Profile: ProfileHermetic}, nil); err == nil {
		t.Fatal("RunLines with nil consumer succeeded, want error")
	}
}
