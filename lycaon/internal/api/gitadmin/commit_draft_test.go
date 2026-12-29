package gitadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type draftProvider struct {
	calls []modelcall.CompletionRequest
}

func (*draftProvider) ID() string                       { return "draft" }
func (*draftProvider) Models() []modelcall.ModelInfo    { return []modelcall.ModelInfo{{ID: "lite"}} }
func (*draftProvider) Profile() providerprofile.Profile { return providerprofile.Profile{} }
func (p *draftProvider) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.calls = append(p.calls, req)
	return &modelcall.Completion{Content: "Subject\n\nBody"}, nil
}
func (*draftProvider) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, errors.New("unexpected streaming draft")
}

func TestCommitDraftHostPolicyAndAttribution(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("LYCAON_DEV", "1")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	dir := t.TempDir()
	for _, policy := range []llm.UtilityCallsPolicy{llm.UtilityCallsEnabled, llm.UtilityCallsDisabled} {
		feed, err := modelfeed.New(modelfeed.Options{GetBytes: func(context.Context, string) ([]byte, error) {
			return nil, errors.New("offline")
		}})
		testutil.FailErr(t, "model feed", err)
		svc, err := llm.NewService(t.Context(), nil, nil, feed, policy)
		testutil.FailErr(t, "service", err)
		t.Cleanup(func() { testutil.FailErr(t, "close service", svc.Close(context.Background())) })
		provider := &draftProvider{}
		svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
		testutil.FailErr(t, "register", svc.Registry.Register(provider))
		testutil.FailErr(t, "lite route", svc.Policy.PutGlobal(llm.ModelPolicy{
			Lite: llm.ModelRef{ProviderID: provider.ID(), Model: "lite"},
		}))
		handler := &Handler{LLMService: svc, Sessions: &session.Host{
			Coordinator: &coordinatorcontrol.Service{Model: &promptsource.Model{}},
		}}
		subject, err := handler.draftCommitMessage(t.Context(), dir, "+new line")
		if policy == llm.UtilityCallsDisabled {
			if !errors.Is(err, compaction.ErrNoLiteProvider) || subject != "" || len(provider.calls) != 0 {
				t.Fatalf("disabled draft: %q, %v, calls=%d", subject, err, len(provider.calls))
			}
			continue
		}
		testutil.FailErr(t, "draft", err)
		if subject != "Subject" || len(provider.calls) != 1 {
			t.Fatalf("draft: %q, calls=%d", subject, len(provider.calls))
		}
		call := provider.calls[0]
		if call.Debug.ProducerKind != modelcall.ProducerCommitDraft || call.Debug.ProjectDir != dir || call.Composition != modelcall.CompositionHostUtility {
			t.Fatalf("draft ownership: %+v, composition=%v", call.Debug, call.Composition)
		}
	}
}

type failingDiffManager struct {
	git.GitManager
	stagedOut    string
	stagedErr    error
	unstagedOut  string
	unstagedErr  error
	untrackedOut string
	untrackedErr error
}

func (m *failingDiffManager) Diff(_ context.Context, _ string, opts git.GitDiffOpts) (string, error) {
	if opts.Staged {
		return m.stagedOut, m.stagedErr
	}
	return m.unstagedOut, m.unstagedErr
}

func (m *failingDiffManager) UntrackedDiff(_ context.Context, _ string) (string, error) {
	return m.untrackedOut, m.untrackedErr
}

type stubDrafter struct {
	calls int
}

func (d *stubDrafter) Summarize(_ context.Context, _, _ string, _ int) (string, error) {
	d.calls++
	return "partial draft", nil
}

func TestCombinedDiffReportsEachReadFailure(t *testing.T) {
	stagedErr := errors.New("staged diff failed")
	unstagedErr := errors.New("unstaged diff failed")
	untrackedErr := errors.New("untracked diff failed")

	cases := []struct {
		name    string
		mgr     *failingDiffManager
		wantErr error
	}{
		{
			name: "staged read fails",
			mgr: &failingDiffManager{
				stagedErr:    stagedErr,
				unstagedOut:  "diff unstaged",
				untrackedOut: "diff untracked",
			},
			wantErr: stagedErr,
		},
		{
			name: "unstaged read fails",
			mgr: &failingDiffManager{
				stagedOut:    "diff staged",
				unstagedErr:  unstagedErr,
				untrackedOut: "diff untracked",
			},
			wantErr: unstagedErr,
		},
		{
			name: "untracked read fails",
			mgr: &failingDiffManager{
				stagedOut:    "diff staged",
				unstagedOut:  "diff unstaged",
				untrackedErr: untrackedErr,
			},
			wantErr: untrackedErr,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diff, err := combinedDiff(t.Context(), tc.mgr, t.TempDir())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("combinedDiff err = %v, want %v", err, tc.wantErr)
			}
			if diff != "" {
				t.Fatalf("combinedDiff returned partial diff %q on error", diff)
			}
		})
	}

	okMgr := &failingDiffManager{
		stagedOut:    "staged",
		unstagedOut:  "unstaged",
		untrackedOut: "untracked",
	}
	diff, err := combinedDiff(t.Context(), okMgr, t.TempDir())
	testutil.FailErr(t, "combinedDiff all ok", err)
	if diff != "staged\nunstaged\nuntracked" {
		t.Fatalf("combinedDiff = %q, want concatenated diff", diff)
	}
}

func TestHandleGitCommitMessageReportsReadFailure(t *testing.T) {
	dir, realMgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-draft",
		Name:  "Draft",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), []git.RootSpec{{ID: "root-1", Label: "main", Path: dir}})
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	cases := []struct {
		name string
		mgr  *failingDiffManager
	}{
		{
			name: "staged read fails",
			mgr:  &failingDiffManager{GitManager: realMgr, stagedErr: errors.New("staged fail"), unstagedOut: "+u", untrackedOut: "+n"},
		},
		{
			name: "unstaged read fails",
			mgr:  &failingDiffManager{GitManager: realMgr, stagedOut: "+s", unstagedErr: errors.New("unstaged fail"), untrackedOut: "+n"},
		},
		{
			name: "untracked read fails",
			mgr:  &failingDiffManager{GitManager: realMgr, stagedOut: "+s", unstagedOut: "+u", untrackedErr: errors.New("untracked fail")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drafter := &stubDrafter{}
			h := &Handler{
				ProjectRegistry: &stubProjectRegistry{project: proj},
				Board:           &board.SnapshotBuilder{Git: tc.mgr},
				CommitDrafter:   drafter,
				git:             realMgr,
				responses:       &httpio.Responder{Logger: slog.Default()},
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/projects/proj-draft/git/repos/"+repos[0].ID+"/commit-message", nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", proj.ID)
			rctx.URLParams.Add("repo_id", repos[0].ID)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

			w := httptest.NewRecorder()
			h.HandleGitCommitMessage(w, req)

			var body wire.ErrorResponse
			testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &body))
			if body.Code != wire.ApiErrorCodeGitDraftFailed {
				t.Fatalf("code = %q, want %q (status=%d body=%s)", body.Code, wire.ApiErrorCodeGitDraftFailed, w.Code, w.Body.String())
			}
			if drafter.calls != 0 {
				t.Fatalf("CommitDrafter called %d times on read failure, want 0", drafter.calls)
			}
		})
	}
}
