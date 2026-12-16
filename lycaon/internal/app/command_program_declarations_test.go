package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type declarationRoots struct{ work workspace.Inventory }

func (r *declarationRoots) WithInventory(_ context.Context, use func(workspace.Inventory) error) error {
	return use(r.work)
}

func TestProgramDeclarationsReadThePersonsDraft(t *testing.T) {
	for _, firstSQL := range []bool{false, true} {
		t.Run(fmt.Sprintf("sqlite-first=%v", firstSQL), func(t *testing.T) {
			ctx := t.Context()
			f, service, p := documentProgram(t)
			host, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: configlayout.FindModuleRoot(), Catalog: extpackstest.StockCatalog(t)})
			testutil.FailErr(t, "production host", err)
			original := f.Runtime
			testutil.FailErr(t, "native programs", host.Commands.SetProgramServices(toolhost.ProgramServices{
				Recorder: f.Recorder, Blobs: original.Blobs, Projector: original.Projector, Progress: original.Progress,
				Sessions: original.Sessions, Provenance: original.Provenance, SourceObserver: original.SourceObserver,
			}))
			host.Commands.SetBackgroundRegistry(f.Background)
			t.Cleanup(func() { repochange.CloseRoot(f.Dir) })
			registry := &declarationRoots{work: workspace.Inventory{
				Scope: workspace.Scope{Project: p.ID, Session: f.Session, Actor: prompts.CoordinatorProfileID},
				Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "1", Visible: true, ReadOnly: true}},
			}}
			session := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), func() error { t.Error("declaration reads created private state"); return workspace.ErrUnavailable })
			t.Cleanup(func() { testutil.FailErr(t, "close directory", session.Close()) })
			frame, err := session.Capture(ctx, registry, registry.work.Scope)
			testutil.FailErr(t, "capture project", err)
			var launches atomic.Int32
			f.Configure = func(tc *tools.ToolContext) {
				tc.Identity.Agent = prompts.CoordinatorProfileID
				tc.Source.Roots[0].Variable = registry.work.Roots[0].Variable
				tc.Host.Databases = frame
				tc.Source.AskMode, tc.Source.ReadOnly = true, true
				tc.Turn.TurnSurfaceID = "observe_investigate"
				tc.Turn.TurnOfferedToolNames = []string{"command"}
				tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return workspace.ErrUnavailable }
			}
			run := func(source string, allow bool) string {
				t.Helper()
				raw, err := f.Invoke(t, ctx, "command", map[string]any{"command": source}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					return host.Registry.Run(ctx, "command", args, tc)
				})
				if err != nil {
					reject := toolrejection.AsToolReject(err)
					if allow || reject == nil || reject.Code != "COMMAND_DATABASE_STOPPED" || reject.Data["database_kind"] != string(shell.Stale) || reject.Data["database_commits"] != int64(0) || strings.Contains(raw, "Witness") {
						t.Fatalf("unexpected refusal on %s allow=%t: %+v %#v %q", source, allow, err, reject, raw)
					}
					return ""
				}
				var running command.RunningProgramResult
				if json.Unmarshal([]byte(raw), &running) == nil && running.State == "running" {
					_, _, err = f.Background.Lifecycle.Wait(ctx, f.Session, running.Handle)
					testutil.FailErr(t, "join", err)
					raw, err = host.Commands.ProgramReceiptResult(ctx, f.Session, running.ProgramID)
					testutil.FailErr(t, "settled receipt", err)
				}
				var result command.ProgramOutcome
				testutil.FailErr(t, "command outcome", json.Unmarshal([]byte(raw), &result))
				if !allow && (result.Refusal == nil || result.Refusal.Code != "COMMAND_DATABASE_STOPPED" || result.Refusal.Details["database_kind"] != string(shell.Stale) || result.Stdout != "") {
					t.Fatalf("not a stale database refusal: %+v", result)
				}
				if result.CompletedEffects != 0 || result.UncertainEffects != 0 || result.NativeGaps != 0 || (result.Status == 0) != allow || allow && result.Stderr != "" || !allow && strings.Contains(raw, "Witness") {
					t.Fatalf("unexpected %s result: %+v", source, result)
				}
				return result.Stdout
			}
			const tags = "readtags --project-tags -l"
			const query = `sqlite3 -readonly "$db/root.db" 'SELECT name FROM definitions ORDER BY name'`
			commands := []string{tags, query}
			if firstSQL {
				commands[0], commands[1] = commands[1], commands[0]
			}
			const name = "declarations.go"
			src := func(symbol string) string { return "package probe\nfunc " + symbol + "() {}\n" }
			published := src("SavedWitness")
			path := filepath.Join(f.Dir, name)
			testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(published), 0600))
			var doc *editordoc.Document
			symbols := []string{"SavedWitness", "FirstWitness", "OtherWitness"}
			for i, current := range symbols {
				switch i {
				case 1:
					doc = typeHumanDraft(t, service, p, name, src(current))
				case 2:
					doc, err = service.ReplaceSnapshot(ctx, doc.ID, p.ID, editordoc.SnapshotReplacement{DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision}, Content: src(current), EOL: "lf"})
					testutil.FailErr(t, "replace draft", err)
				}
				for range 2 {
					for _, command := range commands {
						output := run(command, true)
						for _, symbol := range symbols {
							if strings.Contains(output, symbol) != (symbol == current) {
								t.Fatalf("%s returned stale declarations for %s: %q", command, current, output)
							}
						}
					}
				}
				if doc != nil {
					live, err := service.CurrentSnapshot(ctx, p.ID, doc.ID)
					testutil.FailErr(t, "read pinned draft", err)
					if !live.Dirty || live.Draft != src(current) || live.Revision != doc.Revision {
						t.Fatalf("read changed draft %+v", live)
					}
				}
			}
			registry.work.Roots[0].Visible = false
			run(query, false)
			registry.work.Roots[0].Visible = true
			registry.work.Roots[0].Authority = "2"
			run(query, false)
			live, err := service.CurrentSnapshot(ctx, p.ID, doc.ID)
			testutil.FailErr(t, "draft after refused reads", err)
			if !live.Dirty || live.Draft != src(symbols[2]) || live.Revision != doc.Revision {
				t.Fatal("refused read changed the live draft")
			}
			saved, err := os.ReadFile(path)
			testutil.FailErr(t, "check saved content", err)
			if string(saved) != published || launches.Load() != 0 {
				t.Fatalf("saved=%q launches=%d", saved, launches.Load())
			}
		})
	}
}
