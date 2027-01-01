package security

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func managedScreeningFixture(t *testing.T) (*Runtime, *secretmatch.Matcher, *sessionstore.Repositories, *credentialstore.Store) {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "root-1", testdbseed.DefaultProjectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets, Context: "durable screening test",
	}, func(string) bool { return true })
	b := New(t.Context(), database, nil, nil, nil)
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x5a}, 32))
	testutil.FailErr(t, "build fingerprinter", err)
	matcher.SetFingerprinter(fp)
	b.InstallEvidence(t.Context(), matcher, fp)
	b.capabilities.Store(secretcap.NewWithStore(database, values, func(root string, values []secretmatch.Remembered) { b.Harvest.Remember(root, values...) }))
	b.BindTranscript(matcher, nil)
	t.Cleanup(b.ReleaseRedactors)
	return b, matcher, sessionstore.NewSQL(database), values
}

func TestManagedSecretsAreScreenedBeforeTranscriptPersistenceAndPublication(t *testing.T) {
	b, matcher, store, values := managedScreeningFixture(t)
	database := store.DB()
	owner := testdbseed.OwnerID(t, database)
	raw := "orchard-secret-synthetic-only-9d41"
	put, err := b.Capabilities().Put(t.Context(), secretcap.PutRequest{
		ProjectID: testdbseed.DefaultProjectID, OperationID: "file-mark", Name: "Orchard file token",
		Purpose: "durable screening test", Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked,
		PersonID: owner, Value: raw,
	})
	testutil.FailErr(t, "mark file secret without a chat", err)

	for _, role := range []wire.MessageRole{wire.MessageRoleUser, wire.MessageRoleAssistant, wire.MessageRoleTool} {
		t.Run(string(role), func(t *testing.T) {
			msg := wire.Message{ID: string(role), Role: role, Content: "Public first\ntoken=" + raw + "\nPublic last"}
			batch := []wire.Message{msg}
			testutil.FailErr(t, "append raw message", store.Transcript.AppendMessages(t.Context(), "root-1", batch...))
			assertManagedMessageScreened(t, batch[0], raw)
			var content string
			testutil.FailErr(t, "inspect actual durable bytes", database.QueryRowContext(t.Context(), "SELECT content FROM messages WHERE id = ?", msg.ID).Scan(&content))
			if strings.Contains(content, raw) {
				t.Fatal("raw managed value was persisted")
			}
			updated, err := storetest.ReplaceMessage(t.Context(), store.Transcript, "root-1", msg.ID, msg)
			testutil.FailErr(t, "replace raw message", err)
			assertManagedMessageScreened(t, updated, raw)
		})
	}
	// The general matcher also covers non-transcript capture owners.
	safe := observability.RedactCaptureText("diagnostic token=" + raw)
	if strings.Contains(safe, raw) {
		t.Fatal("unattributed diagnostic retained managed bytes")
	}
	// Scoped request evidence supplies the current capability reference.
	evidence, err := b.Capabilities().ScreeningValues(t.Context(), testdbseed.DefaultProjectID, "root-1")
	testutil.FailErr(t, "resolve request evidence", err)
	request := secretmatch.WithScreeningValues(t.Context(), evidence)
	projected, _ := llm.RedactMessageForStorage(request, matcher, wire.Message{Content: raw})
	if projected.Content != put.Metadata.Reference {
		t.Fatalf("current request lost its scoped handle: %q", projected.Content)
	}

	_, err = b.Capabilities().ReplaceValue(t.Context(), secretcap.ReplaceValueRequest{ProjectID: testdbseed.DefaultProjectID, Reference: put.Metadata.Reference, Value: "orchard-rotated-secret-only"})
	testutil.FailErr(t, "rotate project secret", err)
	_, err = b.Capabilities().RevokeProject(t.Context(), testdbseed.DefaultProjectID, put.Metadata.Reference, owner)
	testutil.FailErr(t, "revoke project secret", err)
	restored := secretcap.NewWithStore(database, values, nil)
	testutil.FailErr(t, "restore evidence after restart", restored.Reconcile(t.Context()))
	b.capabilities.Store(restored)
	retained, _ := llm.RedactMessageForStorage(t.Context(), matcher, wire.Message{Content: raw + " orchard-rotated-secret-only"})
	assertManagedMessageScreened(t, retained, raw, "orchard-rotated-secret-only")
}

func assertManagedMessageScreened(t *testing.T, message wire.Message, secrets ...string) {
	t.Helper()
	encoded, err := json.Marshal(message)
	testutil.FailErr(t, "marshal publication", err)
	for _, secret := range secrets {
		if bytes.Contains(encoded, []byte(secret)) {
			t.Fatal("publication retained managed plaintext")
		}
	}
	if message.HostSecretRedaction == nil || message.HostSecretRedaction.Occurrences() == 0 {
		t.Fatal("screened publication lacks host provenance")
	}
}

func TestMarkingAProjectSecretRescreensExistingTaskHistory(t *testing.T) {
	for name, cancelOnCommit := range map[string]bool{"active request": false, "canceled after commit": true} {
		t.Run(name, func(t *testing.T) {
			b, matcher, store, _ := managedScreeningFixture(t)
			raw := "orchard-retrospective-secret-91d4"
			testutil.FailErr(t, "append before marking", store.Transcript.AppendMessages(t.Context(), "root-1", wire.Message{ID: "old-tool", Role: wire.MessageRoleTool, Content: "token=" + raw}))
			requestCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelOnCommit {
				b.Capabilities().AddScreeningInvalidationObserver(func(context.Context, string) { cancel() })
			}
			mgr := session.NewHost(store, session.Models{Client: nil, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
			b.BindTranscript(matcher, mgr.Runner.Transcript)
			put, err := b.Capabilities().Put(requestCtx, secretcap.PutRequest{
				ProjectID: testdbseed.DefaultProjectID, OperationID: "late-mark", Name: "Late token", Purpose: "screen earlier reads",
				Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked, PersonID: testdbseed.OwnerID(t, store.DB()), Value: raw,
			})
			testutil.FailErr(t, "mark an already-read value", err)
			if cancelOnCommit && requestCtx.Err() == nil {
				t.Fatal("fixture did not cancel the committed request")
			}
			for {
				messages, err := store.Transcript.GetMessages(t.Context(), "root-1")
				testutil.FailErr(t, "read rescreened history", err)
				if len(messages) == 1 && !strings.Contains(messages[0].Content, raw) {
					assertManagedMessageScreened(t, messages[0], raw)
					if messages[0].Content != "token="+put.Metadata.Reference {
						t.Fatal("rescreened history lost the visible capability reference")
					}
					return
				}
				if t.Context().Err() != nil {
					t.Fatal("marking a project secret left earlier tool plaintext in storage")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestTranscriptSweepUsesTheCapabilityVisibleToItsTree(t *testing.T) {
	b, matcher, store, _ := managedScreeningFixture(t)
	const value = "orchard-scope-fixture"
	testdbseed.InsertSession(t, store.DB(), "root-2", testdbseed.DefaultProjectID)
	for _, root := range []string{"root-1", "root-2"} {
		msg := wire.Message{ID: "prior-" + root, Role: wire.MessageRoleTool, Content: value}
		testutil.FailErr(t, "append prior observation", store.Transcript.AppendMessages(t.Context(), root, msg))
	}
	put, err := b.Capabilities().Put(t.Context(), secretcap.PutRequest{
		ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "root-1", SessionID: "root-1",
		OperationID: "chat-adoption", Name: "Fixture", Purpose: "check transcript references",
		Scope: secretcap.ScopeChat, Origin: secretcap.OriginDetected, Value: value,
	})
	testutil.FailErr(t, "register chat capability", err)
	mgr := session.NewHost(store, session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	service := mgr.Runner.Transcript
	service.SetRedactor(func(ctx context.Context, message wire.Message) (wire.Message, bool) {
		return llm.RedactMessageForStorage(ctx, matcher, message)
	})
	service.SetSweepEvidence(b.Capabilities().ScreeningValues)
	for _, root := range []string{"root-1", "root-2"} {
		service.SweepSessionTree(t.Context(), root, 1)
		message, err := store.Transcript.GetMessage(t.Context(), root, "prior-"+root)
		testutil.FailErr(t, "read screened observation", err)
		assertManagedMessageScreened(t, message, value)
		hasReference := message.Content == put.Metadata.Reference
		if hasReference != (root == "root-1") {
			t.Fatalf("unexpected reference visibility for %s", root)
		}
		for _, span := range message.HostSecretRedaction.Spans {
			if (span.Kind == wire.RedactionKindManagedReference) != hasReference {
				t.Fatal("reference provenance disagrees with the stored representation")
			}
		}
	}
}

func TestRuntimeRedactorRebindingRetainsManagedScreening(t *testing.T) {
	b, matcher, store, _ := managedScreeningFixture(t)
	b.InstallEvidence(t.Context(), matcher, b.Fingerprinter)
	b.BindTranscript(matcher, nil)
	raw := "orchard-rebound-secret-synthetic-only"
	_, err := b.Capabilities().Put(t.Context(), secretcap.PutRequest{
		ProjectID: testdbseed.DefaultProjectID, OperationID: "rebound-screen", Name: "Rebound token", Purpose: "owner replacement screening",
		Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked, PersonID: testdbseed.OwnerID(t, store.DB()), Value: raw,
	})
	testutil.FailErr(t, "mark secret after redactor replacement", err)
	testutil.FailErr(t, "persist through rebound screening", store.Transcript.AppendMessages(t.Context(), "root-1", wire.Message{ID: "rebound-message", Role: wire.MessageRoleTool, Content: "observed " + raw}))
	messages, err := store.Transcript.GetMessages(t.Context(), "root-1")
	testutil.FailErr(t, "read rebound screened bytes", err)
	if len(messages) != 1 {
		t.Fatalf("rebound messages = %d", len(messages))
	}
	assertManagedMessageScreened(t, messages[0], raw)
	if got := observability.RedactCaptureText("observed " + raw); strings.Contains(got, raw) {
		t.Fatal("replacing catalog redactor left managed capture plaintext")
	}
	b.ReleaseRedactors()
	b.ReleaseRedactors()
}

// A command's late file changes are stored while its result is screened for a
// secret marked in between. The result keeps the withheld value's reference.
func TestALateChangeToAResultKeepsTheSecretWithheldMeanwhile(t *testing.T) {
	ctx := t.Context()
	b, matcher, store, _ := managedScreeningFixture(t)
	const value = "orchard-meanwhile-secret-7c20"
	testutil.FailErr(t, "append result", store.Transcript.AppendMessages(ctx, "root-1", wire.Message{
		ID: "result", Role: wire.MessageRoleTool, Content: "token=" + value,
		ToolResult: &wire.ToolResult{Tool: "command", ToolCallID: "call", Content: "token=" + value},
	}))
	screened := func(repos *sessionstore.Repositories) *transcript.Service {
		service := session.NewHost(repos, session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry()).Runner.Transcript
		service.SetRedactor(func(ctx context.Context, message wire.Message) (wire.Message, bool) {
			return llm.RedactMessageForStorage(ctx, matcher, message)
		})
		service.SetSweepEvidence(b.Capabilities().ScreeningValues)
		return service
	}
	sweeping := screened(store)
	var reference string
	contended := sessionstore.NewSQL(testdbfixture.BeforeWrite(store.DB(), func() {
		put, err := b.Capabilities().Put(ctx, secretcap.PutRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "meanwhile", Name: "Meanwhile token", Purpose: "screen an earlier result",
			Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked, PersonID: testdbseed.OwnerID(t, store.DB()), Value: value,
		})
		testutil.FailErr(t, "mark the value", err)
		reference = put.Metadata.Reference
		sweeping.SweepSessionTree(ctx, "root-1", 1)
	}))
	screened(contended).AppendProgramEffects(ctx, "root-1", "call", tools.ProgramEffects{FilesChanged: true})

	got, err := store.Transcript.GetMessage(ctx, "root-1", "result")
	testutil.FailErr(t, "read result", err)
	assertManagedMessageScreened(t, got, value)
	if got.Content != "token="+reference || got.ToolResult.Content != "token="+reference {
		t.Fatal("the late change replaced the reference the screening had stored")
	}
	if got.ToolResult.FilesChanged == nil || !*got.ToolResult.FilesChanged {
		t.Fatal("the late change is missing")
	}
}
