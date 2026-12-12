package observability

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
)

func TestNewServeLoggerWritesToFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.log")
	t.Setenv("LYCAON_LOG_FILE", path)
	t.Setenv("LYCAON_LOG_LEVEL", "info")

	logger := NewServeLogger()
	if got := ActiveLogFilePath(); got != path {
		t.Fatalf("ActiveLogFilePath() = %q want %q", got, path)
	}

	logger.Info("hello file")

	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read file", err)
	if !strings.Contains(string(data), "hello file") {
		t.Fatalf("log file missing message: %q", data)
	}
}

func TestNewServeLoggerMissingFileContinuesOnStderr(t *testing.T) {
	t.Setenv("LYCAON_LOG_FILE", "")
	if got := ResolveLogFilePath(); got != "" {
		t.Fatalf("ResolveLogFilePath() = %q want empty", got)
	}
	logger := NewServeLogger()
	if got := ActiveLogFilePath(); got != "" {
		t.Fatalf("ActiveLogFilePath() = %q want empty", got)
	}
	logger.Info("stderr only")
}

func TestNewServeLoggerInvalidPathFallsBackToStderr(t *testing.T) {
	t.Setenv("LYCAON_LOG_FILE", "/dev/null/not-a-file/serve.log")
	logger := NewServeLogger()
	if got := ActiveLogFilePath(); got != "" {
		t.Fatalf("ActiveLogFilePath() = %q want empty on open failure", got)
	}
	logger.Warn("still works")
}

func TestNewServeLoggerRedactsSyntheticCredentialsInBothDestinations(t *testing.T) {
	const bearerSecret = "tok_c5_serve_bearer_1199"
	const catalogSecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	const nestedSecret = "sk_c5_serve_nested_2288"

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build matcher", err)
	release := SetCaptureRedactor(func(s string) string { return matcher.RedactString(context.Background(), s) })
	t.Cleanup(release)

	logPath := filepath.Join(t.TempDir(), "serve-redaction.log")
	t.Setenv("LYCAON_LOG_FILE", logPath)
	t.Setenv("LYCAON_LOG_LEVEL", "info")

	var stderrBuf bytes.Buffer
	sink := newConsoleSink(&stderrBuf, consoleQueueLines, consoleQueueBytes)
	logger := newServeLogger(sink)
	t.Cleanup(closeServeLogFile)

	bound := Component(logger, "api").With("request_id", "req-42", "bound_auth", "Bearer "+bearerSecret)
	bound.Error("api handler failed",
		"error_class", "bad_gateway",
		"err", fmt.Errorf("upstream status=502 token=%s", catalogSecret),
		slog.Group("upstream",
			slog.String("provider", "openrouter"),
			slog.String("detail", "api_key="+nestedSecret),
		),
	)

	testutil.FailErr(t, "flush console sink", sink.flush(t.Context()))
	fileData, err := os.ReadFile(logPath)
	testutil.FailErr(t, "read log file", err)

	for name, dest := range map[string]string{
		"stderr": stderrBuf.String(),
		"file":   string(fileData),
	} {
		for _, secret := range []string{bearerSecret, catalogSecret, nestedSecret} {
			exposure.Absent(t, dest, secret)
		}
		for _, want := range []string{
			"component=api",
			"request_id=req-42",
			"error_class=bad_gateway",
			"upstream.provider=openrouter",
			"upstream status=502",
			"[REDACTED]",
		} {
			if !strings.Contains(dest, want) {
				t.Fatalf("%s output missing %q:\n%s", name, want, dest)
			}
		}
	}
}
