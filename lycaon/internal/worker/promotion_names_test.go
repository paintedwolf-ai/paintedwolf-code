package worker

import (
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteKeepsTheSelectedNames(t *testing.T) {
	for _, mode := range []string{"primary", "other"} {
		t.Run(mode, func(t *testing.T) {
			primary := t.TempDir()
			source, subdir, prefix := primary, "", ""
			var extra []projectroot.RootRef
			if mode == "other" {
				source = t.TempDir()
				extra = append(extra, projectroot.RootRef{ID: "other", Path: source})
				dir, err := projectroot.BranchDirForID("other")
				testutil.FailErr(t, "secondary folder", err)
				subdir, prefix = dir, "@other/"
			}
			names := []string{"z", " z", "z ", " "}
			rng := rand.New(rand.NewPCG(41, 57))
			for range 4 {
				name := fmt.Sprintf("%x", rng.Uint32())
				if runtime.GOOS != "windows" {
					name += `\x`
				}
				names = append(names, " "+name, name+" ")
			}
			write := func(root, who string) {
				t.Helper()
				for _, name := range names {
					testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(root, name), []byte(who+name+"\n"), 0o644))
				}
			}
			write(source, "base")
			service, id := completedWorkerResult(t, primary, func(branch string) {
				write(filepath.Join(branch, subdir), "worker")
			}, extra...)
			write(source, "project")
			preview, err := service.PreviewForSession(t.Context(), "parent", id, "full", nil)
			testutil.FailErr(t, "preview neighbors", err)
			seen := map[string]bool{}
			for _, conflict := range preview.Conflicts {
				if seen[conflict.Path] {
					t.Fatalf("repeated conflict for %q", conflict.Path)
				}
				seen[conflict.Path] = true
			}
			rootID := "root"
			if len(extra) > 0 {
				rootID = extra[0].ID
			}
			want := map[sourcefeed.Address]string{}
			var choices []any
			for i, name := range names {
				if !seen[prefix+name] {
					t.Fatalf("missing conflict for %q in %v", prefix+name, seen)
				}
				action := api.WorkerPromoteResolutionActionKeepTheirs
				if i > 0 && i%2 == 0 {
					action = api.WorkerPromoteResolutionActionKeepOurs
				} else {
					want[sourcefeed.Address{RootID: rootID, Path: name}] = "worker" + name + "\n"
				}
				choices = append(choices, map[string]any{"path": prefix + name, "action": string(action)})
			}
			roots := append([]projectroot.RootRef{{ID: "root", Path: primary, IsPrimary: true}}, extra...)
			var changed []sourcefeed.Address
			t.Cleanup(sourcefeed.Subscribe(testdbseed.DefaultProjectID, sourceworkspace.ID(testdbseed.DefaultProjectID, roots), func(n sourcefeed.Notice) {
				changed = append(changed, n.Changed...)
			}))
			result, err := service.PromoteOverlay(t.Context(), "parent", id, api.PromoteOverlayInput{Resolutions: parsePromoteResolutions(choices)})
			testutil.FailErr(t, "promote neighbors", err)
			if result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promotion = %+v", result)
			}
			for _, name := range names {
				body, ok := want[sourcefeed.Address{RootID: rootID, Path: name}]
				if !ok {
					body = "project" + name + "\n"
				}
				got, err := os.ReadFile(filepath.Join(source, name))
				if err != nil || string(got) != body {
					t.Fatalf("%q landed %q, %v, want %q", name, got, err, body)
				}
			}
			checkPromotedNames(t, service.Queue.(*SQLQueue).store.queries, rootID, changed, want)
		})
	}
}

func checkPromotedNames(t *testing.T, q *db.Queries, rootID string, changed []sourcefeed.Address, want map[sourcefeed.Address]string) {
	t.Helper()
	heads, err := q.ListSourceRootHeads(t.Context(), db.ListSourceRootHeadsParams{ProjectID: testdbseed.DefaultProjectID, RootID: rootID})
	testutil.FailErr(t, "read landed history", err)
	if len(changed) != len(want) || len(heads) != len(want) {
		t.Fatalf("got %v and %d history entries, want %v", changed, len(heads), want)
	}
	counts := map[sourcefeed.Address]int{}
	for _, addr := range changed {
		counts[addr]++
	}
	for _, head := range heads {
		addr := sourcefeed.Address{RootID: head.RootID, Path: head.Path}
		body, ok := want[addr]
		if !ok || counts[addr] != 1 || head.ContentSha256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
			t.Fatalf("unexpected history for %q, digest %q, events %v", addr, head.ContentSha256, changed)
		}
		delete(counts, addr)
	}
}
