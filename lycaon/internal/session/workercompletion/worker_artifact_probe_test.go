package workercompletion_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
)

func emptyScratch(context.Context, string) (bool, error) { return false, nil }

type fakeArtifactGit struct {
	git.GitManager
	status      *git.GitStatus
	statusErr   error
	compare     git.GitComparison
	compareErr  error
	requireAuth bool
	compareBase string
	compareHead string
}

func (f *fakeArtifactGit) Status(ctx context.Context, _ string) (*git.GitStatus, error) {
	if f.requireAuth {
		if _, _, err := gitexec.MakeScratch(ctx, "artifact-probe-auth-*"); err != nil {
			return nil, err
		}
	}
	return f.status, f.statusErr
}

func (f *fakeArtifactGit) Compare(ctx context.Context, _, base, head string) (git.GitComparison, error) {
	if f.requireAuth {
		if _, _, err := gitexec.MakeScratch(ctx, "artifact-probe-auth-*"); err != nil {
			return git.GitComparison{}, err
		}
	}
	f.compareBase = base
	f.compareHead = head
	return f.compare, f.compareErr
}

// TestGitWorkspaceChangeCheckerAuthorizesHostProbeUnderAgentEntry verifies that
// the host-side workspace probe marks Status and Compare calls with a named
// gitexec host purpose rather than failing with ErrLaunchAuthorityRequired.
func TestGitWorkspaceChangeCheckerAuthorizesHostProbeUnderAgentEntry(t *testing.T) {
	const baseOID = "1111111111111111111111111111111111111111"
	agentCtx := gitexec.AgentEntry(t.Context())
	if _, _, err := gitexec.MakeScratch(agentCtx, "artifact-probe-raw-*"); !errors.Is(err, gitexec.ErrLaunchAuthorityRequired) {
		t.Fatalf("raw AgentEntry MakeScratch err = %v, want ErrLaunchAuthorityRequired", err)
	}

	for _, tc := range []struct {
		name        string
		gitStub     *fakeArtifactGit
		wantChanged bool
	}{
		{
			name: "clean",
			gitStub: &fakeArtifactGit{
				status:      &git.GitStatus{Dirty: false},
				compare:     git.GitComparison{BaseOID: baseOID, HeadOID: baseOID},
				requireAuth: true,
			},
			wantChanged: false,
		},
		{
			name: "uncommitted edit",
			gitStub: &fakeArtifactGit{
				status:      &git.GitStatus{Dirty: true},
				requireAuth: true,
			},
			wantChanged: true,
		},
		{
			name: "commit since base",
			gitStub: &fakeArtifactGit{
				status:      &git.GitStatus{Dirty: false},
				compare:     git.GitComparison{BaseOID: baseOID, HeadOID: "2222222222222222222222222222222222222222"},
				requireAuth: true,
			},
			wantChanged: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := &workercompletion.GitWorkspaceChangeChecker{Git: tc.gitStub, Scratch: emptyScratch}
			changed, err := checker.HasChanges(agentCtx, t.TempDir(), baseOID)
			testutil.FailErr(t, "HasChanges under AgentEntry", err)
			if changed != tc.wantChanged {
				t.Fatalf("HasChanges = %v, want %v", changed, tc.wantChanged)
			}
		})
	}
}
