package exec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func testEffectLocation(path string) *fseffect.Location {
	return &fseffect.Location{Root: filepath.Dir(path), Rel: filepath.Base(path)}
}

func TestRunPipelineStdinLiteral(t *testing.T) {
	dir := t.TempDir()
	res, err := RunPipeline(context.Background(), []Stage{
		{Name: "grep", Args: []string{"needle"}},
	}, ExecOpts{Launch: HostLaunch("exec test"),
		Dir:            dir,
		Timeout:        10 * time.Second,
		MaxOutputBytes: 4096,
		Stdin:          &StdinSpec{Literal: []byte("hay needle hay\n")},
	})
	testutil.FailErr(t, "RunPipeline grep stdin", err)
	if res.ExitCode != 0 {
		t.Fatalf("exit = %d", res.ExitCode)
	}
	if !strings.Contains(string(res.Output), "needle") {
		t.Fatalf("output = %q", res.Output)
	}
}

func TestRunPipelineStdinFromFile(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.txt")
	testutil.FailErr(t, "WriteFile", os.WriteFile(inPath, []byte("alpha\nbeta\n"), 0o644))

	res, err := RunPipeline(context.Background(), []Stage{
		{Name: "grep", Args: []string{"beta"}},
	}, ExecOpts{Launch: HostLaunch("exec test"),
		Dir:            dir,
		Timeout:        10 * time.Second,
		MaxOutputBytes: 4096,
		Stdin:          &StdinSpec{From: testEffectLocation(inPath)},
	})
	testutil.FailErr(t, "RunPipeline stdin file", err)
	if !strings.Contains(string(res.Output), "beta") {
		t.Fatalf("output = %q", res.Output)
	}
}

func TestRunPipelineInlineEnv(t *testing.T) {
	dir := t.TempDir()
	res, err := RunPipeline(context.Background(), []Stage{
		{Name: "printenv", Args: []string{"PW_TEST_IO_PROBE"}},
	}, ExecOpts{Launch: HostLaunch("exec test"),
		Dir:            dir,
		Timeout:        10 * time.Second,
		MaxOutputBytes: 256,
		InlineEnv:      map[string]string{"PW_TEST_IO_PROBE": "seen"},
	})
	testutil.FailErr(t, "RunPipeline env", err)
	if !strings.Contains(string(res.Output), "seen") {
		t.Fatalf("output = %q", res.Output)
	}
}

func TestRunPipelineStdinLiteralTooLarge(t *testing.T) {
	_, err := RunPipeline(context.Background(), []Stage{
		{Name: "cat", Args: nil},
	}, ExecOpts{Launch: HostLaunch("exec test"),
		Timeout: 5 * time.Second,
		Stdin:   &StdinSpec{Literal: []byte(strings.Repeat("x", DefaultMaxStdinBytes+1))},
	})
	if !errors.Is(err, ErrStdinTooLarge) {
		t.Fatalf("err = %v, want ErrStdinTooLarge", err)
	}
}

func TestRunPipelineInlineEnvRejectsGIT(t *testing.T) {
	_, err := RunPipeline(context.Background(), []Stage{
		{Name: "true", Args: nil},
	}, ExecOpts{Launch: HostLaunch("exec test"),
		Timeout:   5 * time.Second,
		InlineEnv: map[string]string{"GIT_DIR": "/tmp"},
	})
	if !errors.Is(err, ErrBlockedEnvKey) {
		t.Fatalf("err = %v, want ErrBlockedEnvKey", err)
	}
}

type closeTrackingReader struct {
	r      *strings.Reader
	closed bool
}

func (c *closeTrackingReader) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *closeTrackingReader) Close() error               { c.closed = true; return nil }

func TestRunPipelineDoesNotCloseBorrowedStdinReader(t *testing.T) {
	in := &closeTrackingReader{r: strings.NewReader("hello\n")}
	res, err := RunPipeline(context.Background(), []Stage{
		{Name: "cat", Args: nil},
	}, ExecOpts{Launch: HostLaunch("exec test"),
		Timeout:        5 * time.Second,
		MaxOutputBytes: 4096,
		Stdin:          &StdinSpec{Reader: in},
	})
	testutil.FailErr(t, "RunPipeline cat borrowed stdin", err)
	if res.ExitCode != 0 || string(res.Output) != "hello\n" {
		t.Fatalf("exit=%d output=%q", res.ExitCode, string(res.Output))
	}
	if in.closed {
		t.Fatal("RunPipeline closed a borrowed StdinSpec.Reader")
	}
}

func TestRunPipelineExitsPromptlyWithSilentOSPipeStdin(t *testing.T) {
	r, w, err := os.Pipe()
	testutil.FailErr(t, "create os pipe", err)
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	res, err := RunPipeline(context.Background(), []Stage{
		{Name: "sh", Args: []string{"-c", "exit 0"}},
	}, ExecOpts{
		Launch:         HostLaunch("exec test"),
		Timeout:        5 * time.Second,
		MaxOutputBytes: 4096,
		Stdin:          &StdinSpec{Reader: r},
	})
	testutil.FailErr(t, "RunPipeline sh with silent os.Pipe stdin", err)
	if res.ExitCode != 0 {
		t.Fatalf("exit=%d, want 0", res.ExitCode)
	}
}
