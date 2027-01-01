package page_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/pkg/api"
)

// answeringPerson records each approval request and answers it at once. Requests
// about a file whose name is in refuses are rejected.
type answeringPerson struct {
	hitl.CheckpointManager
	refuses string
	asked   [][]string
	last    api.CheckpointStatus
}

func (p *answeringPerson) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	files := req.ProposedAction.Invocation.ResolvedFiles
	p.asked = append(p.asked, files)
	p.last = api.CheckpointStatusApproved
	if p.refuses != "" && slices.ContainsFunc(files, func(f string) bool { return filepath.Base(f) == p.refuses }) {
		p.last = api.CheckpointStatusRejected
	}
	return &hitl.CheckpointResponse{CheckpointID: "review", Status: api.CheckpointStatusPending}, nil
}

func (p *answeringPerson) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: id, Status: p.last,
		Result: &hitl.DecisionResult{Approved: p.last == api.CheckpointStatusApproved},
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

// capturedPage is the call's result as the caller reads it.
type capturedPage struct {
	Mime      string `json:"mime"`
	Hint      string `json:"hint"`
	Downloads []struct {
		Path    string `json:"path"`
		State   string `json:"state"`
		Refusal string `json:"refusal"`
	} `json:"downloads"`
}

// Every saved file is reviewed at its own path before it appears. A person is
// asked once for one change, and once for all files of a call.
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
	rule := func(category, pattern, effect string) string {
		return fmt.Sprintf("  - category: %s\n    pattern: %q\n    effect: %s\n", category, pattern, effect)
	}
	askForCapture := rule("tool", "capture_page", "ask")
	declined, byRule := policycode.ApprovalDenied.String(), policycode.ApprovalRuleDenied.String()

	for _, tc := range []struct {
		name, rules string
		files       []string
		outside     bool
		// person is the file whose request a person declines.
		person string
		// asks lists the paths below the destination each expected request names.
		asks [][]string
		// refused maps each file left out to its refusal.
		refused map[string]string
	}{
		{name: "ordinary file in the project", files: []string{"report.txt"}},
		{name: "agent instructions in the project", files: []string{"AGENTS.md"}, asks: [][]string{{"AGENTS.md"}}},
		{name: "ordinary file in an approved outside folder", files: []string{"report.txt"}, outside: true, asks: [][]string{{"."}}},
		{name: "credential file in an approved outside folder", files: []string{"credentials.json", "report.txt"}, outside: true, asks: [][]string{{"."}, {"credentials.json"}}},
		{name: "ordinary file when captures ask", files: []string{"report.txt"}, rules: askForCapture, asks: [][]string{{"."}}},
		{name: "outside folder when captures ask", files: []string{"report.txt"}, outside: true, rules: askForCapture, asks: [][]string{{"."}}},
		{name: "path rule for the file when captures ask", files: []string{"report.txt"}, rules: askForCapture + rule("path", "report.txt", "ask"), asks: [][]string{{"."}, {"report.txt"}}},
		{name: "path rule for the folder and the file", files: []string{"report.txt"}, rules: rule("path", "**", "ask"), asks: [][]string{{"."}, {"report.txt"}}},
		{name: "agent instructions when captures ask", files: []string{"AGENTS.md"}, rules: askForCapture, asks: [][]string{{"."}, {"AGENTS.md"}}},
		{
			name: "folder rule refuses one kind", files: []string{"run.sh", "report.txt"}, rules: rule("path", "saved/*.sh", "deny"),
			refused: map[string]string{"run.sh": byRule},
		},
		{
			name: "folder rule asks for every file", files: []string{"run.sh", "report.txt", "notes.txt"}, rules: rule("path", "saved/**", "ask"),
			asks: [][]string{{"."}, {"run.sh", "report.txt", "notes.txt"}},
		},
		{
			name: "declined files leave the ordinary one", files: []string{"AGENTS.md", "report.txt", "run.sh"}, person: "AGENTS.md",
			rules:   rule("path", "*.sh", "ask"),
			asks:    [][]string{{"AGENTS.md", "run.sh"}},
			refused: map[string]string{"AGENTS.md": declined, "run.sh": declined},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admissiontest.Enable(t)
			if tc.rules != "" {
				configtest.Overlay(t, map[config.Rel]string{config.SecurityApprovals: "rules:\n" + tc.rules})
			}
			root := fspath.CanonicalPath(t.TempDir())
			var html strings.Builder
			html.WriteString("<!doctype html>")
			actions := []any{}
			for i, file := range tc.files {
				id := fmt.Sprintf("download-%d", i)
				fmt.Fprintf(&html, "<a id=%q download=%q href=\"payload.txt\">Download</a> ", id, file)
				actions = append(actions, map[string]any{"type": "click", "selector": "#" + id})
			}
			testutil.FailErr(t, "write page", os.WriteFile(filepath.Join(root, "index.html"), []byte(html.String()), 0o600))
			testutil.FailErr(t, "write payload", os.WriteFile(filepath.Join(root, "payload.txt"), []byte("saved bytes"), 0o600))
			dest, named := filepath.Join(root, "saved"), "saved"
			testutil.FailErr(t, "create destination", os.Mkdir(dest, 0o750))
			if tc.outside {
				dest = outsideFolder(t)
				named = dest
			}
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "create approval store", err)
			sources := settingstest.EmptySources()
			sources.Locations, err = sensitivepath.Load(sensitivepath.Bundled())
			testutil.FailErr(t, "load protected places", err)
			gate := settings.NewRuleApprovalGate(store, sources)
			boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register capture", registry.Register("capture_page", page.CaptureHandler(pool, nil, nil)))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "coordinator")
			person := &answeringPerson{refuses: tc.person}
			executor.Approvals.SetCheckpointManager(t.Context(), person, gate)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()

			effects := &tools.ToolInvocationOut{}
			output, err := executor.Invoke(ctx, "capture_page", map[string]any{
				"project_dir": ".", "download_dir": named,
				"viewport": map[string]any{"width": 320, "height": 180},
				"actions":  actions,
			}, tools.ToolContext{
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "capture", Agent: "coordinator"},
				Effects:  tools.InvocationEffects{Out: effects},
			})
			// The page was used, so the call completes with its picture whatever was refused.
			testutil.FailErr(t, "capture with download", err)
			if effects.Visual == nil || len(effects.Visual.Bytes) == 0 {
				t.Error("the capture lost its picture")
			}
			var got capturedPage
			testutil.FailErr(t, "read the result", json.Unmarshal([]byte(output), &got))
			if (got.Hint != "") != (len(tc.refused) != 0) || len(got.Downloads) != len(tc.files) {
				t.Fatalf("result = %+v", got)
			}
			for i, file := range tc.files {
				saved, download := filepath.Join(dest, file), got.Downloads[i]
				state := browser.DownloadCompleted
				if tc.refused[file] != "" {
					state = browser.DownloadDenied
				}
				if download.Path != saved || download.State != state || download.Refusal != tc.refused[file] {
					t.Errorf("%s reported as %+v, want %s %q", saved, download, state, tc.refused[file])
				}
				data, readErr := os.ReadFile(saved)
				if tc.refused[file] != "" {
					if !errors.Is(readErr, fs.ErrNotExist) {
						t.Errorf("refused download reached %s: %q, %v", saved, data, readErr)
					}
				} else if readErr != nil || string(data) != "saved bytes" {
					t.Errorf("saved %s = %q, %v", saved, data, readErr)
				}
			}
			var asked [][]string
			for _, files := range person.asked {
				var names []string
				for _, file := range files {
					if rel, relErr := filepath.Rel(dest, file); relErr == nil && filepath.IsLocal(rel) {
						names = append(names, rel)
					}
				}
				asked = append(asked, names)
			}
			if !slices.EqualFunc(asked, tc.asks, slices.Equal[[]string]) {
				t.Fatalf("requests named %v, want %v", asked, tc.asks)
			}
		})
	}
}
