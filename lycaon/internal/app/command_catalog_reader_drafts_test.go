package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type catalogExample struct {
	Program string                     `json:"program"`
	Setup   map[string]json.RawMessage `json:"setup"`
}

// catalogReaders are the catalog commands whose every declared effect needs
// only read authority, each with its documented example.
func catalogReaders(t *testing.T) map[string]catalogExample {
	t.Helper()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	readers := map[string]catalogExample{}
	for _, spec := range catalog.Commands {
		readOnly := len(spec.Effects) > 0
		for _, effect := range spec.Effects {
			readOnly = readOnly && len(effect.Requires) == 1 && effect.Requires[0] == "read"
		}
		if !readOnly {
			continue
		}
		var example catalogExample
		testutil.FailErr(t, "decode example for "+spec.Name, json.Unmarshal(spec.Example, &example))
		if example.Program == "" {
			t.Fatalf("read command %s has no runnable example", spec.Name)
		}
		readers[spec.Name] = example
	}
	if len(readers) == 0 {
		t.Fatal("the catalog declares no read-only commands")
	}
	return readers
}

// refuseAsThePerson declines an approval a reader asks for through the
// person's checkpoint API, so the call settles, and reports it: a command that
// only reads the project completes without asking the person.
func refuseAsThePerson(t *testing.T, baseURL, sessionID, checkpointID string) {
	call := func(method, url string, body []byte) ([]byte, int) {
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			t.Errorf("checkpoint request: %v", err)
			return nil, 0
		}
		req.Header.Set("Authorization", "Bearer py-api-reopen-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("checkpoint request: %v", err)
			return nil, 0
		}
		defer func() { _ = resp.Body.Close() }()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return out.Bytes(), resp.StatusCode
	}
	raw, status := call(http.MethodGet, baseURL+"/v1/sessions/"+sessionID+"/checkpoints?status=pending", nil)
	var list struct {
		Checkpoints []struct {
			ID           string `json:"id"`
			ToolApproval *struct {
				Plan struct {
					Reasons []string `json:"reasons"`
				} `json:"plan"`
			} `json:"tool_approval"`
		} `json:"checkpoints"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &list) != nil {
		t.Errorf("list checkpoints: %d %s", status, raw)
		return
	}
	for _, checkpoint := range list.Checkpoints {
		if checkpoint.ID != checkpointID {
			continue
		}
		if checkpoint.ToolApproval != nil {
			t.Errorf("reader asked the person for approval: %v", checkpoint.ToolApproval.Plan.Reasons)
		} else {
			t.Errorf("reader opened checkpoint %s", checkpointID)
		}
		payload, _ := json.Marshal(map[string]any{"kind": "tool_approval", "action": "reject"})
		if raw, status := call(http.MethodPost, baseURL+"/v1/sessions/"+sessionID+"/checkpoints/"+checkpointID, payload); status != http.StatusOK {
			t.Errorf("refuse checkpoint: %d %s", status, raw)
		}
		return
	}
	t.Errorf("checkpoint %s is not pending: %s", checkpointID, raw)
}

// savedVariant has the draft's length and line structure but different bytes,
// so size and line metadata agree while any content read tells them apart.
func savedVariant(draft string) string {
	out := []byte(draft)
	for i, b := range out {
		switch {
		case b >= 'a' && b <= 'z':
			out[i] = 'a' + (b-'a'+1)%26
		case b >= 'A' && b <= 'Z':
			out[i] = 'A' + (b-'A'+1)%26
		case b >= '0' && b <= '9':
			out[i] = '0' + (b-'0'+1)%10
		}
	}
	return string(out)
}

// Every catalog command that reads project files serves the person's unsaved
// draft over the saved bytes: run over a tree whose saved files differ from the
// open drafts, its output equals the output over the same text saved. It
// completes no effects, saves nothing and leaves every draft open. A reader
// added to the catalog joins through its declared effects and example.
func TestEveryCatalogReaderServesThePersonsDraft(t *testing.T) {
	ctx := t.Context()
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "py-api-reopen-token")
	configtest.Overlay(t, map[config.Rel]string{
		config.DistroMCP: "providers:\n  - id: svca\n    command: \"true\"\n    args: []\n    enabled: false\n",
	})
	_, err := documentcore.Binary()
	testutil.FailErr(t, "document core", err)
	wsDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "workspace", err)
	appInst, err := Build(ctx, configuration.Config{
		DBPath: filepath.Join(t.TempDir(), "catalog-readers.db"), ListenAddr: "127.0.0.1:0", ConfigRoot: configlayout.FindModuleRoot(),
		TestMCPConnector:          &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"svca": {{Name: "do"}}}},
		TestMCPGlobalOverridePath: filepath.Join(t.TempDir(), "mcp-override.yaml"),
	})
	testutil.FailErr(t, "app.Build", err)
	defer func() { _ = appInst.Close() }()
	ts := httptest.NewServer(appInst.Server)
	defer ts.Close()
	proj := mustCreateProjectHTTP(t, ts.URL, wsDir)
	sess := mustCreateBuildSessionHTTP(t, ts.URL, proj.ID)
	rootID := proj.Roots[0].ID
	editor := appInst.Server.Sources.Workspace.Watch.EditorDocuments
	p := &project.Project{ID: proj.ID, Roots: []project.Root{{ID: rootID, ProjectID: proj.ID, Path: wsDir, IsPrimary: true}}}
	pinned := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	outputDir, scratchDir := t.TempDir(), t.TempDir()
	run := func(t *testing.T, source string) command.ProgramOutcome {
		t.Helper()
		tc := tools.ToolContext{
			Host:     tools.InvocationHost{SessionOutputDir: outputDir, SessionScratchDir: scratchDir},
			Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: sess.ID, RootSessionID: sess.ID, UserTurn: 1, ToolCallID: uuid.NewString()},
			Source: tools.InvocationSource{SourceWorkspaceKind: wire.SourceWorkspaceKindProject, ProjectSourceBranch: sourcebranch.Trunk, ActiveRootID: rootID,
				SourceLedger: appInst.Server.Sources.Workspace.SourceLedger, EditorDocuments: editorDocumentsAdapter{service: editor},
				Roots: []projectroot.RootRef{{ID: rootID, Label: "main", Path: wsDir}}},
		}
		args := map[string]any{"command": source}
		contract, _ := toolcontract.Lookup("command")
		receipt, err := appInst.Sessions.Invocations.Begin(ctx, invocation.Start{ProjectID: proj.ID, SessionID: sess.ID, ToolCallID: tc.Identity.ToolCallID, ToolName: "command", Args: args, Contract: contract})
		testutil.FailErr(t, "begin command receipt", err)
		tc.Invocation.ID = receipt.ID
		raw, err := appInst.ToolRegistry.Run(hitl.WithCheckpointWaitNotification(ctx, func(_ context.Context, id string) {
			go refuseAsThePerson(t, ts.URL, sess.ID, id)
		}), "command", args, tc)
		testutil.FailErr(t, "command "+source, err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
		return out
	}

	i := 0
	for name, example := range catalogReaders(t) {
		i++
		dir := fmt.Sprintf("reader-%03d", i)
		t.Run(name, func(t *testing.T) {
			drafts := map[string]string{}
			for file, raw := range example.Setup {
				path := filepath.Join(wsDir, dir, file)
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
				var text string
				var special struct {
					Symlink   string `json:"symlink"`
					Directory bool   `json:"directory"`
				}
				switch {
				case json.Unmarshal(raw, &text) == nil:
					testutil.FailErr(t, "write "+file, os.WriteFile(path, []byte(text), 0o644))
					testutil.FailErr(t, "pin time "+file, os.Chtimes(path, pinned, pinned))
					if savedVariant(text) != text {
						drafts[filepath.ToSlash(filepath.Join(dir, file))] = text
					}
				case json.Unmarshal(raw, &special) == nil && special.Symlink != "":
					testutil.FailErr(t, "link "+file, os.Symlink(special.Symlink, path))
				case json.Unmarshal(raw, &special) == nil && special.Directory:
					testutil.FailErr(t, "directory "+file, os.MkdirAll(path, 0o755))
				default:
					t.Fatalf("unknown setup entry %s: %s", file, raw)
				}
			}
			source := "cd " + dir + " && " + example.Program
			saved := run(t, source)

			documents := map[string]*editordoc.Document{}
			for rel, text := range drafts {
				path := filepath.Join(wsDir, filepath.FromSlash(rel))
				testutil.FailErr(t, "save variant "+rel, os.WriteFile(path, []byte(savedVariant(text)), 0o644))
				testutil.FailErr(t, "pin time "+rel, os.Chtimes(path, pinned, pinned))
				doc, err := editor.Open(ctx, p, rel, rootID, "", "window", nil)
				testutil.FailErr(t, "open "+rel, err)
				typed, err := editor.ReplaceSnapshot(ctx, doc.ID, p.ID, editordoc.SnapshotReplacement{DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision}, Content: text, EOL: "lf"})
				testutil.FailErr(t, "type "+rel, err)
				documents[rel] = typed
			}
			drafted := run(t, source)
			if drafted.Status != saved.Status || drafted.Stdout != saved.Stdout || drafted.Stderr != saved.Stderr || drafted.CompletedEffects != 0 || saved.CompletedEffects != 0 {
				t.Fatalf("%s over drafts = %+v, over the same text saved = %+v", source, drafted, saved)
			}
			for rel, doc := range documents {
				live, err := editor.CurrentSnapshot(ctx, p.ID, doc.ID)
				testutil.FailErr(t, "document "+rel, err)
				disk, err := os.ReadFile(filepath.Join(wsDir, filepath.FromSlash(rel)))
				testutil.FailErr(t, "disk "+rel, err)
				if !live.Dirty || live.Draft != drafts[rel] || live.Revision != doc.Revision || string(disk) != savedVariant(drafts[rel]) {
					t.Fatalf("%s changed %s: draft=%+v disk=%q", name, rel, live, disk)
				}
			}
		})
	}
}
