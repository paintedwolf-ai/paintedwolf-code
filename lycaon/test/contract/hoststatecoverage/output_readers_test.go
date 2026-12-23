package hoststatecoverage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func (f *deliveryFixture) checkNative(t *testing.T, seed hoststate.OutputSeed, turn hoststate.OutputTurn, path, key string) {
	t.Helper()
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: turn.Agent, SessionID: turn.Session},
		Host:     tools.InvocationHost{SessionScratchDir: turn.ScratchDir, SessionOutputDir: turn.OutputDir, SessionOutputViews: f.views},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: f.data, IsPrimary: true}}, ActiveRootID: "root"},
	}
	if seed.Worker {
		tc.Identity.WorkerJobID = "job"
	}
	reads := projectpaths.NewReadSession(nil, tc)
	defer reads.Close()
	resolved, err := reads.Resolve(t.Context(), path)
	if seed.Grant != "ready" {
		if err == nil {
			t.Fatalf("seed %+v resolved unavailable output %q", seed, path)
		}
		return
	}
	if !seed.Command {
		return
	}
	contractcheck.FailErr(t, "resolve advertised native path", err)
	file, err := reads.Open(t.Context(), resolved)
	contractcheck.FailErr(t, "open advertised native path", err)
	defer file.Close()
	body, err := io.ReadAll(file)
	contractcheck.FailErr(t, "read advertised native path", err)
	checkDeliveryBody(t, seed, string(body), key)
	if _, err := projectpaths.ResolveWrite(t.Context(), nil, tc, path); err == nil {
		t.Fatalf("seed %+v output writable", seed)
	}
	other := f.dirs[!seed.Worker]
	foreign := filepath.Join(turn.OutputDir, strings.TrimPrefix(path, "@output/"))
	tc.Host.SessionOutputDir, tc.Host.SessionScratchDir = other.Output, other.Scratch
	if _, err := projectpaths.ResolveRead(t.Context(), nil, tc, foreign); err == nil {
		t.Fatalf("seed %+v resolved other session output %q", seed, foreign)
	}
}

type outputProbe struct {
	seed      hoststate.OutputSeed
	turn      hoststate.OutputTurn
	path, key string
}

// Batch paths for each mount set into one guest so the matrix never launches
// one interpreter per combination. The guest checks the exact occurrence.
func checkPythonOutputs(t *testing.T, probes []outputProbe) {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python unavailable")
	}
	contractcheck.FailErr(t, "locate portable Python image", err)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	contractcheck.FailErr(t, "start portable Python", err)
	t.Cleanup(func() { contractcheck.FailErr(t, "close portable Python", svc.Close(context.Background())) })
	type mount struct{ session, scratch, output string }
	groups := map[mount][]outputProbe{}
	for _, p := range probes {
		k := mount{p.turn.Session, p.turn.ScratchDir, p.turn.OutputDir}
		groups[k] = append(groups[k], p)
	}
	if len(groups) != 8 {
		t.Fatalf("expected eight mount sets, got %d", len(groups))
	}
	for _, group := range groups {
		runOutputGuest(t, svc, group)
	}
}

func runOutputGuest(t *testing.T, svc *portablepython.Service, group []outputProbe) {
	t.Helper()
	turn := group[0].turn
	roots := []pythondocuments.HostRootConfig{{ID: "root", Dir: t.TempDir(), ReadOnly: true}}
	specs := []pythondocuments.RootSpec{{ID: "root", Label: "root", Default: true, ReadOnly: true}}
	for label, dir := range map[string]string{projectroot.VirtualScratchLabel: turn.ScratchDir, projectroot.VirtualOutputLabel: turn.OutputDir} {
		if dir != "" {
			roots = append(roots, pythondocuments.HostRootConfig{ID: label, Dir: dir, ReadOnly: true})
			specs = append(specs, pythondocuments.RootSpec{ID: label, Label: label, ReadOnly: true})
		}
	}
	var rows [][2]string
	for _, p := range group {
		want := p.key
		if p.seed.Grant != "ready" {
			want = ""
		}
		rows = append(rows, [2]string{p.path, want})
	}
	raw, err := json.Marshal(rows)
	contractcheck.FailErr(t, "encode output paths", err)
	code := "rows = " + string(raw) + "\n" + `import os
for path, key in rows:
    full = '/workspace/' + path
    if key:
        with open(full) as f:
            if key not in f.read():
                raise ValueError(path)
    elif os.path.exists(full):
        raise ValueError(path)
print(len(rows))`
	id := group[0].key
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID: id, CallID: id, SessionID: turn.Session, Actor: turn.Agent, ReadOnly: true, Roots: roots, RootSpecs: specs,
		RawArgs: map[string]any{"code": code},
	})
	contractcheck.FailErr(t, "read Python output paths", err)
	if !resp.CleanCompletion || strings.TrimSpace(resp.Stdout) != fmt.Sprint(len(rows)) {
		t.Fatalf("guest %s output %q stderr %q stop %+v", id, resp.Stdout, resp.Stderr, resp.Stop)
	}
}
