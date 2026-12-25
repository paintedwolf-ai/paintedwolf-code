package hostcontracts

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// heldGitReader keeps each head read running until its context ends.
type heldGitReader struct {
	entered chan struct{}
	ended   atomic.Bool
}

func (r *heldGitReader) HeadState(ctx context.Context, _ string) gitstate.State {
	r.entered <- struct{}{}
	<-ctx.Done()
	r.ended.Store(true)
	return gitstate.State{}
}

func (r *heldGitReader) RefLogHead(context.Context, string, int) ([]gitstate.RefLogEntry, error) {
	return nil, nil
}

func TestProjectRemovalEndsAWindowsGitReadBeforeDeletion(t *testing.T) {
	root := t.TempDir()
	database := testdbfixture.Open(t, "removal-window.db")
	registry := project.NewSQLRegistry(database)
	p, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: root}}})
	testutil.FailErr(t, "create project", err)
	root = p.Roots[0].Path
	settled := make(chan time.Time)
	close(settled)
	ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return settled }})
	reader := &heldGitReader{entered: make(chan struct{}, 4)}
	endedBeforeDelete := make(chan bool, 1)
	server := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core: hostapi.CoreDependencies{Database: database, Store: sessionstore.NewSQL(database),
			Projects: removalWatchRegistry{Registry: registry, beforeDelete: func() { endedBeforeDelete <- reader.ended.Load() }}},
		Storage: hostapi.StorageDependencies{DataDir: t.TempDir()},
		Source:  hostapi.SourceDependencies{SourceLedger: ledger},
	}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, server)
	sourcefeed.EnsureProjectWatch(t.Context(), nil, p.ID, "", []sourcefeed.RootSpec{{ID: p.Roots[0].ID, WorkspaceID: p.WorkspaceID(), Path: root}}, nil)
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	window, err := ledger.Commands.OpenCommandWindow(t.Context(), sourceledger.CommandWindowInput{
		ProjectID: p.ID, Roots: []sourceledger.RootSpec{{ID: p.Roots[0].ID, Path: root}}, SessionID: "s1",
		ToolCallID: "call-1", ToolName: "command", CommandLine: "make",
	})
	testutil.FailErr(t, "open command window", err)
	ledger.Git.SetGitReader(reader)
	testutil.FailErr(t, "close command window", window.Close(t.Context()))
	testutil.Receive(t, "the settling window reads Git", reader.entered)

	_, err = server.Admin.Project.Removal.Owner.Remove(t.Context(), p.ID, wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
	testutil.FailErr(t, "accept removal", err)
	contractfixture.DrainBackground(t, server)
	if !testutil.Receive(t, "the project is deleted", endedBeforeDelete) {
		t.Fatal("the project was deleted while its command window was still reading Git")
	}
}
