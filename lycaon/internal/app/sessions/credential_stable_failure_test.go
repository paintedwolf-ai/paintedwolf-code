package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func coverageControlledCoverage(t *testing.T) (*credentialFiles, string, *security.Runtime) {
	t.Helper()
	repochangetest.Acquire(t)
	files, rt := coverageCredentialRuntime(t)
	root := attachCredentialRoot(t, files)
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Root: root, Watching: true, Registered: true, Complete: true, Incarnation: 3}
	}
	t.Cleanup(func() {
		testutil.FailErr(t, "close credential index", files.closeCredentialIndex(context.Background()))
	})
	return files, root, rt
}

func TestCredentialStableFailuresAndSharedRecovery(t *testing.T) {
	for _, reason := range []string{projectroot.CoverageReasonOversizedFile, projectroot.CoverageReasonPermissionDenied} {
		t.Run(reason, func(t *testing.T) {
			files, root, rt := coverageControlledCoverage(t)
			// The parent is always processed before its only child, independent of
			// filesystem enumeration order. Exercise the undecodable-byte fallback.
			raw := []byte("# invalid \xff\x00\nTOKEN=coverage-raw-retained-3042\n")
			if _, _, err := textfile.Decode(raw, textfile.LimitsForRaw(credentialFileBytes)); err == nil {
				t.Fatal("fixture no longer exercises raw fallback")
			}
			testutil.FailErr(t, "seed parent", os.WriteFile(filepath.Join(root, ".env"), raw, 0600))
			dir := filepath.Join(root, "protected-fixture")
			testutil.FailErr(t, "create child", os.Mkdir(dir, 0700))
			candidate := filepath.Join(dir, ".env")
			value := []byte("TOKEN=coverage-recovered-7921\n")
			testutil.FailErr(t, "write child", os.WriteFile(candidate, value, 0600))
			if reason == projectroot.CoverageReasonOversizedFile {
				testutil.FailErr(t, "oversize", os.Truncate(candidate, credentialFileBytes+1))
			} else {
				if runtime.GOOS == "windows" {
					t.Skip("mode zero cannot model Windows ACLs")
				}
				testutil.FailErr(t, "deny child", os.Chmod(candidate, 0))
				t.Cleanup(func() { _ = os.Chmod(candidate, 0600) })
				f, err := os.Open(candidate)
				if err == nil {
					_ = f.Close()
					t.Skip("test identity bypasses file permissions")
				}
				if !os.IsPermission(err) {
					t.Fatalf("unexpected access probe error %T", err)
				}
			}
			var scans atomic.Int64
			gates := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			release := [2]func(){sync.OnceFunc(func() { close(gates[0]) }), sync.OnceFunc(func() { close(gates[1]) })}
			defer release[0]()
			defer release[1]()
			joined := make(chan string, 30)
			captureRedactedLogs(t).onPhase(observability.PhaseCredentialWait, observability.PhaseStateEntered, func(rec map[string]any) {
				job, _ := rec["joined_job_id"].(string)
				joined <- job
			})
			files.index.onScan = func(_, _ string) {
				if n := scans.Add(1); n <= 2 {
					<-gates[n-1]
				}
			}
			coverageJoinFailurePass(t, files, joined, release[0], reason)
			if !activeCredentialSecrets(files, "proj-1")["coverage-raw-retained-3042"] {
				t.Fatal("read binding was lost on later failure")
			}
			coverageCheckBlockedRecipients(t, files, rt, reason)
			if scans.Load() != 1 {
				t.Fatalf("persistent failure started %d scans", scans.Load())
			}
			if reason == projectroot.CoverageReasonOversizedFile {
				testutil.FailErr(t, "shrink without event", os.WriteFile(candidate, value, 0600))
			} else {
				testutil.FailErr(t, "restore without event", os.Chmod(candidate, 0600))
			}
			coverageJoinFailurePass(t, files, joined, release[1], "")
			if scans.Load() != 2 || !activeCredentialSecrets(files, "proj-1")["coverage-recovered-7921"] {
				t.Fatalf("expected one successful shared recovery, total scans=%d", scans.Load())
			}
		})
	}
}

func coverageJoinFailurePass(t *testing.T, files *credentialFiles, joined <-chan string, release func(), reason string) {
	t.Helper()
	results := make(chan error, 10)
	for n := range 10 {
		go func() {
			results <- files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: fmt.Sprintf("join-%d", n)})
		}()
	}
	var job string
	for range 10 {
		select {
		case next := <-joined:
			if next == "" || job != "" && next != job {
				t.Fatal("waiters failed to join a single credential job")
			}
			job = next
		case err := <-results:
			t.Fatalf("waiter returned before release (%T)", err)
		case <-t.Context().Done():
			t.Fatal("join barrier canceled")
		}
	}
	release()
	for range 10 {
		err := testutil.Receive(t, "joined credential result", results)
		if reason == "" {
			testutil.FailErr(t, "shared recovery", err)
		} else {
			coverageCheckCoverageError(t, err, reason)
		}
	}
}

func coverageCheckCoverageError(t *testing.T, err error, reason string) {
	t.Helper()
	var issue *projectroot.CoverageIssue
	badPath := strings.Contains(err.Error(), "protected-fixture") || strings.Contains(err.Error(), ".env")
	if reason == projectroot.CoverageReasonOversizedFile {
		badPath = !strings.Contains(err.Error(), "protected-fixture/.env")
	}
	if !errors.As(err, &issue) || issue.Reason != reason || badPath {
		t.Fatalf("unexpected or unsafe coverage failure (%T): %v", err, err)
	}
}

func coverageCheckBlockedRecipients(t *testing.T, files *credentialFiles, rt *security.Runtime, reason string) {
	t.Helper()
	rec := startCoverageAnthropicRecorder(t, nil)
	reg := buildCoverageScreenedRegistry(t, map[string]string{"anthropic-blocked": rec.srv.URL}, rt, nil)
	provider, err := reg.Get("anthropic-blocked")
	testutil.FailErr(t, "get blocked provider", err)
	var entries atomic.Int64
	toolsReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command", toolsReg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		entries.Add(1)
		return "", nil
	}))
	exec := toolexecution.NewExecutor(nil, toolsReg, "")
	for n := range 10 {
		_, err := provider.Complete(t.Context(), modelcall.CompletionRequest{
			Model: "claude-opus-4-7", Debug: modelcall.RequestDebug{ProjectID: "proj-1", SessionID: "blocked", RootSessionID: "blocked"},
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "permitted test message"}},
		})
		coverageCheckCoverageError(t, err, reason)
		_, err = exec.Invoke(t.Context(), "command", map[string]any{"command": "echo ok"}, tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: "proj-1", SessionID: "blocked", ToolCallID: fmt.Sprintf("tc-%d", n)},
			Effects:  tools.InvocationEffects{CredentialFiles: files},
		})
		rejected := toolrejection.AsToolReject(err)
		if rejected == nil || rejected.Code != policycode.OutboundSecretScreenFailed {
			t.Fatalf("unexpected tool failure %T", err)
		}
		message, _ := rejected.Data["reason"].(string)
		if reason == projectroot.CoverageReasonOversizedFile {
			if !strings.Contains(message, "protected-fixture/.env") {
				t.Fatalf("oversized tool rejection did not name the file: %q", message)
			}
		} else if strings.Contains(message, "protected-fixture") || strings.Contains(message, ".env") {
			t.Fatal("tool rejection exposed the candidate")
		}
	}
	if len(rec.snapshot()) != 0 || entries.Load() != 0 {
		t.Fatal("recipient reached with unresolved coverage")
	}
}
