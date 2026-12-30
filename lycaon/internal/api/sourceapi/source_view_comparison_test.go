package sourceapi

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestAcquireRetainedSourceInSameWorkspace(t *testing.T) {
	server := newSourceHandlerFixture(t)
	scope := pagedview.Scope{Person: "person-1", Project: "project-1"}
	workspaceID := "ws-shared-1"

	held := &sourceView{scope: scope, workspaceID: workspaceID, sessionID: "chat-session-1", state: "ready"}
	id, err := server.Views.sourceViewRegistry().registry.Put(scope, held, 1, func(*sourceView) {})
	testutil.FailErr(t, "put held view", err)
	held.id = id

	// Unscoped file views share retained sources within the workspace.
	unscopedView := &sourceView{id: uuid.NewString(), scope: scope, workspaceID: workspaceID, sessionID: ""}
	source := &wire.RetainedComparisonSource{ViewID: held.id, Comparison: "current"}

	acquired, release, err := server.ComparisonViews.acquireRetainedSource(unscopedView, source)
	testutil.FailErr(t, "acquire retained source across session and unscoped view in same workspace", err)
	if acquired.id != held.id {
		t.Fatalf("acquired view id = %q, want %q", acquired.id, held.id)
	}
	release()

	// Peer chats in unbranched workspaces share retained sources.
	peerChatView := &sourceView{id: uuid.NewString(), scope: scope, workspaceID: workspaceID, sessionID: "chat-session-2"}
	acquiredPeer, releasePeer, err := server.ComparisonViews.acquireRetainedSource(peerChatView, source)
	testutil.FailErr(t, "acquire retained source across peer chats in same workspace", err)
	if acquiredPeer.id != held.id {
		t.Fatalf("acquired view id = %q, want %q", acquiredPeer.id, held.id)
	}
	releasePeer()

	otherWorkspaceView := &sourceView{id: uuid.NewString(), scope: scope, workspaceID: "ws-different", sessionID: "chat-session-1"}
	if _, _, err := server.ComparisonViews.acquireRetainedSource(otherWorkspaceView, source); err == nil {
		t.Fatal("expected error acquiring retained source from different workspace, got nil")
	}
}

func TestValidateSourceComparisonIntentAcceptsDeclaredModesAndRejectsUnknown(t *testing.T) {
	for _, mode := range wire.AllSourceComparisonDisplayModeValues() {
		if err := validateSourceComparisonIntent(wire.SourceComparisonIntent{Mode: mode}); err != nil {
			t.Fatalf("declared mode %q rejected: %v", mode, err)
		}
	}
	for _, invalid := range []wire.SourceComparisonDisplayMode{"", "unknown-mode", "FULL"} {
		if err := validateSourceComparisonIntent(wire.SourceComparisonIntent{Mode: invalid}); err == nil {
			t.Fatalf("invalid mode %q accepted, want rejection", invalid)
		}
	}
}

func TestUnavailableWorkingSideNeverReadsMainCheckout(t *testing.T) {
	sha := "deadbeef"
	side := unavailableWorkingSide("root-nested", "a.txt", &sha)
	if side.Availability != wire.SourceContentAvailabilityUnavailable || side.Content != "" {
		t.Fatalf("unavailableWorkingSide = %+v, want unavailable empty content", side)
	}
	before := unavailableWorkingSide("root-nested", "a.txt", nil)
	if before.Availability != wire.SourceContentAvailabilityUnavailable || before.Content != "" {
		t.Fatalf("unavailable before side = %+v, want unavailable empty content", before)
	}
}
