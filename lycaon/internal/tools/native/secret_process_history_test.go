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
	for _, tool := range []string{"command", "verify"} {
		for _, outcome := range []string{secretcap.DeliveryHandedOff, secretcap.DeliveryNotDispatched} {
			t.Run(tool+"/"+outcome, func(t *testing.T) {
				f := programtest.New(t, programtest.Options{Tools: []string{tool}})
				service, ref := processFixtureService(t, f.Database, f.Session)
				f.Runtime.Executor.Secrets.SetSecretResolver(service)
				drafts := &nativefixture.DiskDrafts{}
				if outcome == secretcap.DeliveryNotDispatched {
					drafts.Err = errors.New("fixture draft save unavailable")
				}
				f.Configure = func(tc *tools.ToolContext) { tc.Source.EditorDocuments = drafts }
				handler := (&VerifyTool{Programs: f.Runtime}).Run
				if tool == "command" {
					handler = (&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner()}).Run
				}
				_, err := f.Invoke(t, t.Context(), tool, map[string]any{"command": "external -- /usr/bin/true " + strconv.Quote(ref)}, handler)
				if outcome == secretcap.DeliveryHandedOff {
					testutil.FailErr(t, "run inert external target", err)
				}
				if len(drafts.Calls()) != 1 {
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
