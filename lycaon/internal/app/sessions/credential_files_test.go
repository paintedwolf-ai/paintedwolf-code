package sessions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func credentialFilesFixture(t *testing.T, managed ...string) *credentialFiles {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "credential-files.db")
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO projects(id, name, last_opened_at, created_at) VALUES('proj-1','P','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed project", err)
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x3c}, 32))
	testutil.FailErr(t, "fingerprinter", err)
	files := &credentialFiles{
		harvest: secretharvest.NewRuntime(fp), fp: fp, queries: db.New(sqlDB),
		managed: func(string) []secretmatch.Remembered {
			out := make([]secretmatch.Remembered, 0, len(managed))
			for _, value := range managed {
				out = append(out, secretmatch.Remembered{Secret: value, NonDisclosable: true})
			}
			return out
		},
		exposure: func(context.Context, string, string) error { return nil },
	}
	files.index = newCredentialIndex(files, nil)
	files.index.watch = func(context.Context, string) {}
	return files
}

func harvestedSecrets(files *credentialFiles, root string) map[string]bool {
	out := map[string]bool{}
	for _, v := range files.harvest.ValuesFor(root) {
		out[v.Secret()] = true
	}
	return out
}

// Reading back a file the model wrote harvests only what the model did not
// author and no managed secret protects: the loop the agent's own write caused.
func TestCredentialReadSkipsAuthoredAndManagedValues(t *testing.T) {
	const materialized = "a0VBKPXTbWzsjo2Il49ko0ng"
	files := credentialFilesFixture(t, materialized)
	ctx := context.Background()
	testutil.FailErr(t, "record authorship", files.Authored(ctx, tools.AuthoredCredentialValues{
		ProjectID: "proj-1", RootSessionID: "root", SessionID: "root", ToolCallID: "call-1",
		RootID: "r1", Path: ".env", Values: []string{"todo-web-client"},
	}))
	testutil.FailErr(t, "deliver read", files.Delivered(ctx, tools.CredentialFileRead{
		ProjectID: "proj-1", RootSessionID: "root", RootID: "r1", Path: ".env", Container: ".env",
		Content: "OIDC_CLIENT_ID=todo-web-client\nSESSION_SECRET=" + materialized + "\nAPI_TOKEN=person-typed-token\n",
	}))
	got := harvestedSecrets(files, "root")
	if got["todo-web-client"] {
		t.Fatal("a value the model wrote was harvested as a new secret")
	}
	if got[materialized] {
		t.Fatal("a managed value was harvested as a second secret")
	}
	if !got["person-typed-token"] || len(got) != 1 {
		t.Fatalf("harvested %v, want only the value nobody else accounts for", got)
	}
}

// A value built around a managed secret is found by that secret wherever it is
// sent, so its file adds no second one to ask about.
func TestCredentialReadSkipsValuesAroundAManagedOne(t *testing.T) {
	const managed = "a0VBKPXTbWzsjo2Il49ko0ng"
	files := credentialFilesFixture(t, managed)
	testutil.FailErr(t, "deliver read", files.Delivered(t.Context(), tools.CredentialFileRead{
		ProjectID: "proj-1", RootSessionID: "root", RootID: "r1", Path: ".env", Container: ".env",
		Content: "DATABASE_URL=postgres://app:" + managed + "@db/app\nAUTH=" + base64.StdEncoding.EncodeToString([]byte("user:"+managed)) +
			"\nAPI_TOKEN=person-typed-token\n",
	}))
	if got := harvestedSecrets(files, "root"); !got["person-typed-token"] || len(got) != 1 {
		t.Fatalf("harvested %d values, want only the one without the managed secret", len(got))
	}
}

// Authorship binds to one location: the same bytes in another credential file
// are still that file's evidence.
func TestCredentialAuthorshipIsPerLocation(t *testing.T) {
	files := credentialFilesFixture(t)
	ctx := context.Background()
	testutil.FailErr(t, "record authorship", files.Authored(ctx, tools.AuthoredCredentialValues{
		ProjectID: "proj-1", RootSessionID: "root", SessionID: "root", ToolCallID: "call-1",
		RootID: "r1", Path: ".env", Values: []string{"shared-value-1234"},
	}))
	testutil.FailErr(t, "deliver read", files.Delivered(ctx, tools.CredentialFileRead{
		ProjectID: "proj-1", RootSessionID: "root", RootID: "r1", Path: "secrets/.env", Container: "secrets/.env",
		Content: "TOKEN=shared-value-1234\n",
	}))
	if !harvestedSecrets(files, "root")["shared-value-1234"] {
		t.Fatal("authorship in one file exempted another file's evidence")
	}
}

// A value the session tree already holds as evidence came from a protected
// source, not from the model, so writing it does not record authorship.
func TestCredentialAuthorshipSkipsKnownEvidence(t *testing.T) {
	files := credentialFilesFixture(t)
	ctx := context.Background()
	testutil.FailErr(t, "deliver read", files.Delivered(ctx, tools.CredentialFileRead{
		ProjectID: "proj-1", RootSessionID: "root", RootID: "r1", Path: "person/.env", Container: "person/.env",
		Content: "TOKEN=person-typed-token\n",
	}))
	testutil.FailErr(t, "record authorship", files.Authored(ctx, tools.AuthoredCredentialValues{
		ProjectID: "proj-1", RootSessionID: "root", SessionID: "root", ToolCallID: "call-1",
		RootID: "r1", Path: ".env", Values: []string{"person-typed-token"},
	}))
	authored, err := files.queries.ListCredentialAuthoredValues(ctx, db.ListCredentialAuthoredValuesParams{
		ProjectID: "proj-1", RootID: "r1", Path: ".env",
	})
	testutil.FailErr(t, "list authorship", err)
	if len(authored) != 0 {
		t.Fatalf("a copied secret was recorded as model-authored: %v", authored)
	}
}

// Exposure is recorded for the reading chat before any evidence is admitted.
func TestCredentialReadRecordsExposureFirst(t *testing.T) {
	files := credentialFilesFixture(t)
	var session, path string
	files.exposure = func(_ context.Context, sessionID, container string) error {
		session, path = sessionID, container
		return errors.New("evidence store unavailable")
	}
	err := files.Delivered(context.Background(), tools.CredentialFileRead{
		ProjectID: "proj-1", SessionID: "chat-1", RootSessionID: "root", Container: "web/.env",
		Content: "API_TOKEN=person-typed-token\n",
	})
	if err == nil {
		t.Fatal("a failed exposure record admitted the read")
	}
	if session != "chat-1" || path != "web/.env" {
		t.Fatalf("exposure recorded for %q at %q", session, path)
	}
	if len(harvestedSecrets(files, "root")) != 0 {
		t.Fatal("evidence was admitted without an exposure record")
	}
}

func TestCredentialDeliveryPersistsExposureWithoutHarvest(t *testing.T) {
	database := testdbfixture.Open(t, "delivery.db")
	testdbseed.InsertSession(t, database, "reader", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "other", testdbseed.DefaultProjectID)
	sessions := store.NewSQL(database)
	files := newCredentialFiles(nil, nil, database, func() *secretcap.Service { return nil }, sessions.Evidence, nil)
	read := tools.CredentialFileRead{ProjectID: testdbseed.DefaultProjectID, SessionID: "reader", RootSessionID: "reader", Container: ".env", Content: "API_TOKEN=person-typed-token"}
	testutil.FailErr(t, "deliver credential read without harvesting", files.Delivered(t.Context(), read))
	// A fresh reader must recover exposure from durable evidence, not a warm cache.
	reopened := store.NewSQL(database)
	exposed, err := reopened.Evidence.SessionSecretExposure(t.Context(), "reader")
	testutil.FailErr(t, "recover credential exposure", err)
	other, err := reopened.Evidence.SessionSecretExposure(t.Context(), "other")
	testutil.FailErr(t, "read unrelated chat exposure", err)
	if !exposed || other {
		t.Fatalf("exposure crossed chat identity: reader=%v other=%v", exposed, other)
	}
	read.SessionID = "missing"
	if err := files.Delivered(t.Context(), read); err == nil {
		t.Fatal("missing chat admitted credential delivery")
	}
	var unavailable *credentialFiles
	if err := unavailable.Delivered(t.Context(), read); err == nil {
		t.Fatal("absent exposure recorder admitted credential delivery")
	}
}

func TestCredentialAuthorshipCancellationDoesNotExemptFutureRead(t *testing.T) {
	files := credentialFilesFixture(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	write := tools.AuthoredCredentialValues{ProjectID: "proj-1", RootSessionID: "root", SessionID: "root", ToolCallID: "write-1", RootID: "r1", Path: ".env", Values: []string{"person-typed-token"}}
	if err := files.Authored(canceled, write); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled authorship returned %v", err)
	}
	testutil.FailErr(t, "read after canceled authorship", files.Delivered(t.Context(), tools.CredentialFileRead{ProjectID: "proj-1", RootSessionID: "root", RootID: "r1", Path: ".env", Container: ".env", Content: "API_TOKEN=person-typed-token"}))
	if !harvestedSecrets(files, "root")["person-typed-token"] {
		t.Fatal("canceled write exempted credential evidence")
	}
}

type noSecretResolver struct{}

func (noSecretResolver) SetSecretResolver(*secretcap.Service) {}

type trackingResources struct {
	onTrack func(func(context.Context) error)
}

func (r trackingResources) Track(_ string, _ int, fn func(context.Context) error) {
	if r.onTrack != nil && fn != nil {
		r.onTrack(fn)
	}
}

func (r trackingResources) TrackInput(name string, order int, release func(context.Context) error) {
	r.Track(name, order, release)
}

// A stored secret is never recorded as something the model wrote, whichever
// of the two services startup builds first.
func TestStoredSecretIsNotModelAuthoredInEitherStartupOrder(t *testing.T) {
	const stored, written = "orchard-stored-credential", "orchard-model-placeholder"
	for _, capabilitiesFirst := range []bool{true, false} {
		t.Setenv(configdir.EnvConfigDir, t.TempDir())
		database := testdbfixture.Open(t, "startup-order.db")
		testdbseed.InsertSession(t, database, "root", testdbseed.DefaultProjectID)
		fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x3c}, 32))
		testutil.FailErr(t, "create fingerprinter", err)
		repositories := store.NewSQL(database)
		secrets := security.New(t.Context(), database, repositories, nil, nil)
		secrets.Fingerprinter, secrets.Harvest = fp, secretharvest.NewRuntime(fp)
		runtime := &Runtime{Manager: &session.Host{ToolContext: &toolcontext.Service{}}}
		var closers []func(context.Context) error
		tracker := trackingResources{onTrack: func(fn func(context.Context) error) { closers = append(closers, fn) }}
		t.Cleanup(func() {
			for _, fn := range closers {
				testutil.FailErr(t, "close tracked credential resource", fn(context.Background()))
			}
		})
		steps := []func() error{
			func() error { return secrets.BuildCapabilities(tools.NewDefaultRegistry(), noSecretResolver{}) },
			func() error {
				err := runtime.wireCredentialFiles(t.Context(), CheckpointDependencies{
					Database: database, Directory: t.TempDir(), Sessions: repositories, Security: secrets, Resources: tracker,
				})
				if !capabilitiesFirst && secrets.Capabilities() != nil {
					t.Fatal("expected capabilities to still be nil when credential files wired first")
				}
				return err
			},
		}
		if !capabilitiesFirst {
			slices.Reverse(steps)
		}
		for _, step := range steps {
			testutil.FailErr(t, "start service", step())
		}
		_, err = secrets.Capabilities().Put(t.Context(), secretcap.PutRequest{
			ProjectID: testdbseed.DefaultProjectID, OperationID: "store", Name: "stored value",
			Purpose: "startup order", Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked,
			PersonID: testdbseed.OwnerID(t, database), Value: stored,
		})
		testutil.FailErr(t, "store secret", err)
		files := runtime.Manager.ToolContext.CredentialFiles
		testutil.FailErr(t, "record written values", files.Authored(t.Context(), tools.AuthoredCredentialValues{
			ProjectID: testdbseed.DefaultProjectID, RootSessionID: "root", SessionID: "root", ToolCallID: "write",
			RootID: "r1", Path: ".env", Values: []string{stored, written},
		}))
		authored, err := db.New(database).ListCredentialAuthoredValues(t.Context(), db.ListCredentialAuthoredValuesParams{
			ProjectID: testdbseed.DefaultProjectID, RootID: "r1", Path: ".env",
		})
		testutil.FailErr(t, "list written values", err)
		if want := []string{string(fp.Fingerprint(written))}; !slices.Equal(authored, want) {
			t.Fatalf("capabilities first %v: %d values recorded as model-written, want only the one the model made up", capabilitiesFirst, len(authored))
		}
	}
}
