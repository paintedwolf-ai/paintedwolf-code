package native

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
)

func processFixtureService(t *testing.T, database db.Handle, session string) (*secretcap.Service, string) {
	t.Helper()
	values := credentialstoretest.Open(t, credentialstore.Slot{Path: filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets, Context: "local process receipt"}, func(string) bool { return true })
	service := secretcap.NewWithStore(database, values, nil)
	meta, err := service.Generate(t.Context(), secretcap.GenerateRequest{ProjectID: testdbseed.DefaultProjectID,
		SessionID: session, OperationID: "receipt", Name: "process fixture", Purpose: "local receipt test", Scope: secretcap.ScopeProject})
	testutil.FailErr(t, "generate receipt fixture", err)
	return service, meta.Reference
}

func checkProcessHistory(t *testing.T, service *secretcap.Service, ref, outcome string) {
	t.Helper()
	history, err := service.Uses(t.Context(), testdbseed.DefaultProjectID, ref, 0)
	testutil.FailErr(t, "read fixture history", err)
	if history.Count != 1 || history.Items[0].Delivery != outcome {
		t.Fatalf("expected one %s use, history: %+v", outcome, history.Items)
	}
}

func TestProgramOwnersRecordTargetAcceptance(t *testing.T) {
	for _, check := range []string{"", " | verify"} {
		for _, outcome := range []string{secretcap.DeliveryHandedOff, secretcap.DeliveryNotDispatched} {
			t.Run(outcome+check, func(t *testing.T) {
				f := programtest.New(t, programtest.Options{Tools: []string{"command"}})
				service, ref := processFixtureService(t, f.Database, f.Session)
				f.Runtime.Executor.Secrets.SetSecretResolver(service)
				drafts := &nativefixture.DiskDrafts{}
				if outcome == secretcap.DeliveryNotDispatched {
					drafts.Err = errors.New("fixture draft save unavailable")
				}
				f.Configure = func(tc *tools.ToolContext) { tc.Source.EditorDocuments = drafts }
				handler := (&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner()}).Run
				_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": "external -- /usr/bin/true " + strconv.Quote(ref) + check}, handler)
				if outcome == secretcap.DeliveryHandedOff {
					testutil.FailErr(t, "run inert external target", err)
				}
				// A check saves the drafts before it reads the source.
				saves := 1
				if check != "" {
					saves = 2
				}
				if len(drafts.Calls()) != saves {
					t.Fatalf("draft gate calls=%d, err=%v", len(drafts.Calls()), err)
				}
				checkProcessHistory(t, service, ref, outcome)
			})
		}
	}
}

func TestTerminalOwnersRecordTargetAcceptance(t *testing.T) {
	for _, tool := range []string{"command", "terminal_open", "terminal_send"} {
		for _, outcome := range []string{secretcap.DeliveryHandedOff, secretcap.DeliveryNotDispatched} {
			t.Run(tool+"/"+outcome, func(t *testing.T) {
				f := programtest.New(t, programtest.Options{Tools: []string{"command", "terminal_open", "terminal_send", "terminal_close"}})
				service, ref := processFixtureService(t, f.Database, f.Session)
				drafts := &nativefixture.DiskDrafts{}
				f.Configure = func(tc *tools.ToolContext) { tc.Source.EditorDocuments = drafts }
				args := map[string]any{"command": "/usr/bin/true", "env": map[string]any{"FIXTURE_INPUT": ref}}
				handler := terminal.OpenHandler(f.Background)
				if tool == "command" {
					args = map[string]any{"command": "/usr/bin/true " + ref, "terminal_capture": map[string]any{}}
					handler = (&command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Background: f.Background}).Run
				}
				if tool == "terminal_send" {
					handler = terminal.SendHandler(f.Background)
					script := filepath.Join(f.Dir, "receive.sh")
					testutil.FailErr(t, "write inert terminal reader", os.WriteFile(script, []byte("#!/bin/sh\nstty -echo && touch ready && IFS= read -r _\n"), 0700))
					raw, err := f.Invoke(t, t.Context(), "terminal_open", map[string]any{"command": "./receive.sh"}, terminal.OpenHandler(f.Background))
					testutil.FailErr(t, "open inert terminal reader", err)
					var opened terminal.OpenResult
					testutil.FailErr(t, "read terminal handle", json.Unmarshal([]byte(raw), &opened))
					testutil.WaitFor(t, "terminal is ready with echo disabled", func() bool { _, err := os.Stat(filepath.Join(f.Dir, "ready")); return err == nil })
					args = map[string]any{"id": opened.ID, "input": ref + "{Enter}", "observe": "ack"}
				}
				if outcome == secretcap.DeliveryNotDispatched {
					drafts.Err = errors.New("fixture draft save unavailable")
				}
				_, err := f.Invoke(t, t.Context(), tool, args, func(ctx context.Context, canonical map[string]any, tc tools.ToolContext) (string, error) {
					r, err := service.Resolve(ctx, canonical, secretcap.ResolveContext{ProjectID: testdbseed.DefaultProjectID, ToolCallID: tc.Identity.ToolCallID, ToolName: tool})
					if err != nil {
						return "", err
					}
					defer r.Finish(ctx)
					tc.Effects.Secrets, tc.Effects.CanonicalArgs = r, canonical
					return handler(ctx, r.Arguments, tc)
				})
				if outcome == secretcap.DeliveryHandedOff {
					testutil.FailErr(t, "enter terminal owner", err)
				} else if !errors.Is(err, drafts.Err) {
					t.Fatalf("expected draft gate refusal: %v", err)
				}
				checkProcessHistory(t, service, ref, outcome)
			})
		}
	}
}

func TestTerminalOpenEnvDeliversAdminPasswordReference(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"terminal_open", "terminal_close"}})
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "terminal_open env delivery",
	}, func(string) bool { return true })
	service := secretcap.NewWithStore(f.Database, values, nil)
	meta, err := service.Generate(t.Context(), secretcap.GenerateRequest{
		ProjectID:   testdbseed.DefaultProjectID,
		SessionID:   f.Session,
		OperationID: "gen-admin-pw",
		Name:        "Dashboard admin password",
		Variable:    "ADMIN_PASSWORD",
		Purpose:     "verify terminal_open.env delivery",
		Scope:       secretcap.ScopeProject,
	})
	testutil.FailErr(t, "generate ADMIN_PASSWORD secret", err)
	drafts := &nativefixture.DiskDrafts{}
	f.Configure = func(tc *tools.ToolContext) { tc.Source.EditorDocuments = drafts }

	// Child script writes ADMIN_PASSWORD to a private temp file for exact value verification.
	outPath := filepath.Join(f.Dir, "env_value.txt")
	script := filepath.Join(f.Dir, "check_env.sh")
	scriptBody := "#!/bin/sh\nprintf '%s' \"$ADMIN_PASSWORD\" > " + strconv.Quote(outPath) + "\n"
	testutil.FailErr(t, "write check_env.sh", os.WriteFile(script, []byte(scriptBody), 0o700))

	args := map[string]any{
		"command":    "./check_env.sh",
		"env":        map[string]any{"ADMIN_PASSWORD": meta.Reference},
		"secret_use": map[string]any{"services": []any{"http://127.0.0.1:8080"}},
	}
	var resolvedSecret string
	raw, err := f.Invoke(t, t.Context(), "terminal_open", args, func(ctx context.Context, canonical map[string]any, tc tools.ToolContext) (string, error) {
		r, err := service.Resolve(ctx, canonical, secretcap.ResolveContext{
			ProjectID:  testdbseed.DefaultProjectID,
			ToolCallID: tc.Identity.ToolCallID,
			ToolName:   "terminal_open",
		})
		if err != nil {
			return "", err
		}
		defer r.Finish(ctx)
		if envMap, ok := r.Arguments["env"].(map[string]any); ok {
			resolvedSecret, _ = envMap["ADMIN_PASSWORD"].(string)
		}
		tc.Effects.Secrets, tc.Effects.CanonicalArgs = r, canonical
		return terminal.OpenHandler(f.Background)(ctx, r.Arguments, tc)
	})
	testutil.FailErr(t, "terminal_open with env reference", err)
	if resolvedSecret == "" || resolvedSecret == meta.Reference {
		t.Fatalf("expected resolved ADMIN_PASSWORD distinct from reference %q (raw=%s)", meta.Reference, raw)
	}
	testutil.WaitFor(t, "child wrote ADMIN_PASSWORD value", func() bool {
		data, rerr := os.ReadFile(outPath)
		return rerr == nil && len(data) > 0
	})
	gotBytes, err := os.ReadFile(outPath)
	testutil.FailErr(t, "read env_value.txt", err)
	if string(gotBytes) != resolvedSecret {
		t.Fatalf("child ADMIN_PASSWORD did not match exact resolved secret (len=%d want=%d, isRef=%v, raw=%s)", len(gotBytes), len(resolvedSecret), string(gotBytes) == meta.Reference, raw)
	}
	checkProcessHistory(t, service, meta.Reference, secretcap.DeliveryHandedOff)
}
