package page_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
)

// answeringPerson records each approval request and answers it at once. Requests
// about a file whose name is in refuses are rejected.
type answeringPerson struct {
	hitl.CheckpointManager
	refuses string
	asked   [][]string
	last    hitl.DecisionStatus
}

func (p *answeringPerson) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	files := req.ProposedAction.Invocation.Files
	p.asked = append(p.asked, files)
	p.last = hitl.DecisionStatusApproved
	if p.refuses != "" && slices.ContainsFunc(files, func(f string) bool { return filepath.Base(f) == p.refuses }) {
		p.last = hitl.DecisionStatusRejected
	}
	return &hitl.CheckpointResponse{CheckpointID: "review", Status: hitl.DecisionStatusPending}, nil
}

func (p *answeringPerson) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id, Status: p.last,
		Result: &hitl.DecisionResult{Approved: p.last == hitl.DecisionStatusApproved},
	}, nil
}

func (*answeringPerson) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (*answeringPerson) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func outsideFolder(t *testing.T) string {
	t.Helper()
	// Temporary roots have standing write authority, so the folder must live elsewhere.
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "resolve account home", err)
	dir, err := os.MkdirTemp(account.HomeDir, ".download-review-test-") //nolint:usetesting // Outside the permitted temporary roots, including the test HOME.
	testutil.FailErr(t, "create outside folder", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove outside folder", os.RemoveAll(dir)) })
	return fspath.CanonicalPath(dir)
}

// Every saved file is reviewed at its own path before it appears, and a person is
// asked once for one change.
func TestSavedDownloadsAreReviewedAtTheirFinalPath(t *testing.T) {
	if testing.Short() {
		t.Skip("browser capture")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := browser.NewPool("")
	pool.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(pool.Close)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	askForCapture := "rules:\n  - category: tool\n    pattern: capture_page\n    effect: ask\n"
	askForReport := "  - category: path\n    pattern: report.txt\n    effect: ask\n"

	for _, tc := range []struct {
		name, file, rules string
		outside, refuse   bool
		// asks lists the last path each expected request names.
		asks []string
	}{
		{name: "ordinary file in the project", file: "report.txt"},
		{name: "agent instructions in the project", file: "AGENTS.md", asks: []string{"AGENTS.md"}},
		{name: "refused agent instructions", file: "AGENTS.md", refuse: true, asks: []string{"AGENTS.md"}},
		{name: "ordinary file in an approved outside folder", file: "report.txt", outside: true, asks: []string{"."}},
		{name: "ordinary file when captures ask", file: "report.txt", rules: askForCapture, asks: []string{"."}},
		{name: "outside folder when captures ask", file: "report.txt", outside: true, rules: askForCapture, asks: []string{"."}},
		{name: "path rule for the file when captures ask", file: "report.txt", rules: askForCapture + askForReport, asks: []string{".", "report.txt"}},
		{name: "agent instructions when captures ask", file: "AGENTS.md", rules: askForCapture, asks: []string{".", "AGENTS.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admissiontest.Enable(t)
			if tc.rules != "" {
				configtest.Overlay(t, map[config.Rel]string{config.SecurityApprovals: tc.rules})
			}
			root := fspath.CanonicalPath(t.TempDir())
			html := `<!doctype html><a id="download" download="` + tc.file + `" href="payload.txt">Download</a>`
			testutil.FailErr(t, "write page", os.WriteFile(filepath.Join(root, "index.html"), []byte(html), 0o600))
			testutil.FailErr(t, "write payload", os.WriteFile(filepath.Join(root, "payload.txt"), []byte("saved bytes"), 0o600))
			dest := filepath.Join(root, "saved")
			testutil.FailErr(t, "create destination", os.Mkdir(dest, 0o750))
			if tc.outside {
				dest = outsideFolder(t)
			}
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "create approval store", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register capture", registry.Register("capture_page", page.CaptureHandler(pool, nil, nil)))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "coordinator")
			person := &answeringPerson{}
			if tc.refuse {
				person.refuses = tc.file
			}
			executor.Approvals.SetCheckpointManager(t.Context(), person, gate)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()

			output, err := executor.Invoke(ctx, "capture_page", map[string]any{
				"project_dir": ".", "download_dir": dest,
				"viewport": map[string]any{"width": 320, "height": 180},
				"actions":  []any{map[string]any{"type": "click", "selector": "#download"}},
			}, tools.ToolContext{
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "capture", Agent: "coordinator"},
				Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			})
			saved := filepath.Join(dest, tc.file)
			data, readErr := os.ReadFile(saved)
			if tc.refuse {
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != approvaloutcome.CodeApprovalDenied {
					t.Fatalf("refused download err = %v", err)
				}
				if !errors.Is(readErr, fs.ErrNotExist) {
					t.Fatalf("refused download reached %s: %q, %v", saved, data, readErr)
				}
				if !strings.Contains(output, `"state":"denied"`) {
					t.Fatalf("capture result lost beside the refusal: %s", output)
				}
			} else {
				testutil.FailErr(t, "capture with download", err)
				testutil.FailErr(t, "read saved file", readErr)
				if string(data) != "saved bytes" {
					t.Fatalf("saved = %q", data)
				}
			}
			var asked []string
			for _, files := range person.asked {
				rel, relErr := filepath.Rel(dest, files[len(files)-1])
				testutil.FailErr(t, "relate asked path", relErr)
				asked = append(asked, rel)
			}
			if !slices.Equal(asked, tc.asks) {
				t.Fatalf("requests named %v (%v), want %v", asked, person.asked, tc.asks)
			}
		})
	}
}
