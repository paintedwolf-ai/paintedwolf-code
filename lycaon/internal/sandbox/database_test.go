package sandbox_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
)

func TestDatabaseAuthorityRequiresBothLiveAndFrozenProfiles(t *testing.T) {
	base := sandbox.ToolProfile{ID: "agent", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}
	read, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read effects", err)
	for _, tc := range []struct {
		name        string
		change      func(*sandbox.ToolProfile)
		sql, python bool
	}{
		{"no change", func(*sandbox.ToolProfile) {}, true, true},
		{"ordinary project write restriction", func(p *sandbox.ToolProfile) { p.WriteGlobs = []string{"docs/**"} }, true, true},
		{"unresolved overlay", func(p *sandbox.ToolProfile) { p.ReadGlobs = []string{"work/{self}/**"} }, false, false},
		{"read overlay", func(p *sandbox.ToolProfile) { p.ReadGlobs = []string{"work/{job}/**"} }, false, false},
		{"read-only effects", func(p *sandbox.ToolProfile) { p.CommandEffects = read }, false, false},
		{"command excluded", func(p *sandbox.ToolProfile) { p.DenyTools = []string{"command"} }, false, false},
		{"sql excluded", func(p *sandbox.ToolProfile) { p.DenyTools = []string{"sqlite3"} }, false, false},
		{"python excluded", func(p *sandbox.ToolProfile) { p.DenyTools = []string{"python"} }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			narrow := base
			tc.change(&narrow)
			b := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{base})
			var current sandbox.ToolProfile
			lookups := 0
			b.SetProfileSource(func(_ context.Context, session string) []sandbox.ToolProfile {
				lookups++
				if session != "worker" {
					t.Fatalf("overlay lookup for %q", session)
				}
				return []sandbox.ToolProfile{current}
			})
			ctx := sandbox.WithScopeTokens(sandbox.WithSessionID(t.Context(), "worker"), sandbox.ScopeTokens{Job: "job"})
			for _, pair := range [][2]sandbox.ToolProfile{{base, narrow}, {narrow, base}} {
				current = pair[0]
				frozen, _, err := toolprofiles.NewProfilePolicyEngine(b).FreezeCommandProfile(ctx, base.ID)
				testutil.FailErr(t, "freeze profile", err)
				current = pair[1]
				lookups = 0
				key, visible, writable := b.DatabaseAuthority(frozen, "worker", base.ID)
				python := b.DatabasePythonAllowed(frozen, "worker", base.ID)
				folder := b.PythonFolderAllowed(frozen, "worker", base.ID)
				if folder != (pair[0].ToolAllowed("python") && pair[1].ToolAllowed("python")) {
					t.Errorf("wrong guest key reach %v", folder)
				}
				if lookups != 3 || visible != tc.sql || writable != tc.sql || (key != "") != tc.sql || python != tc.python {
					t.Errorf("frozen %+v then live %+v, read=%v write=%v python=%v lookups=%d", pair[0], pair[1], visible, writable, python, lookups)
				}
			}
		})
	}

	t.Run("both read-only profiles", func(t *testing.T) {
		readOnly := base
		readOnly.CommandEffects = read
		b := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{readOnly})
		b.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
			return []sandbox.ToolProfile{readOnly}
		})
		ctx := sandbox.WithScopeTokens(sandbox.WithSessionID(t.Context(), "worker"), sandbox.ScopeTokens{Job: "job"})
		frozen, _, err := toolprofiles.NewProfilePolicyEngine(b).FreezeCommandProfile(ctx, readOnly.ID)
		testutil.FailErr(t, "freeze read-only profile", err)

		key1, visible, writable := b.DatabaseAuthority(frozen, "worker", readOnly.ID)
		key2, visible2, writable2 := b.DatabaseAuthority(frozen, "worker", readOnly.ID)
		python := b.DatabasePythonAllowed(frozen, "worker", readOnly.ID)
		if !visible || writable || key1 == "" || key1 != key2 || !visible2 || writable2 || !python {
			t.Fatalf("read-only pair: key1=%q key2=%q visible=%v/%v writable=%v/%v python=%v",
				key1, key2, visible, visible2, writable, writable2, python)
		}
	})
}

func TestDatabaseAuthorityRejectsForeignOrMissingListing(t *testing.T) {
	p := sandbox.ToolProfile{ID: "agent", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}
	ctx := sandbox.WithSessionID(t.Context(), "worker")
	b := sandbox.NewBoundary(sandbox.Config{}, nil)
	missing := b.WithListingProfile(ctx, p.ID)
	peer := p
	peer.ID = "peer"
	profiles := []sandbox.ToolProfile{p, peer}
	b.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	other := sandbox.NewBoundary(sandbox.Config{}, profiles)
	foreign := other.WithListingProfile(ctx, p.ID)
	wrongSession := b.WithListingProfile(sandbox.WithSessionID(ctx, "other"), p.ID)
	wrongSession, err := b.WithToolProfileSnapshot(sandbox.WithSessionID(wrongSession, "worker"), p.ID)
	testutil.FailErr(t, "nested snapshot", err)
	for _, trial := range []struct {
		name    string
		ctx     context.Context
		granted bool
	}{
		{"current", b.WithListingProfile(ctx, p.ID), true},
		{"missing", missing, false},
		{"boundary", foreign, false},
		{"profile", b.WithListingProfile(ctx, peer.ID), false},
		{"session", wrongSession, false},
	} {
		key, read, write := b.DatabaseAuthority(trial.ctx, "worker", p.ID)
		python := b.DatabasePythonAllowed(trial.ctx, "worker", p.ID)
		if (key != "") != trial.granted || read != trial.granted || write != trial.granted || python != trial.granted {
			t.Errorf("%s: key=%q read=%v write=%v python=%v", trial.name, key, read, write, python)
		}
	}
}

func TestToolProfileSnapshotClonesAllMutableSlices(t *testing.T) {
	wait := []string{"http_ready"}
	watch := []string{"file_change"}
	records := []recordrelations.Kind{recordrelations.SessionKind}
	roots := []string{"r1"}
	live := sandbox.ToolProfile{
		ID:              "agent",
		Tools:           map[string]bool{"command": true},
		WaitConditions:  wait,
		WatchConditions: watch,
		Records:         records,
		CommandScope:    recordrelations.CommandScopeRecords,
		RootRelations:   roots,
	}
	b := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{live})
	b.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{live}
	})
	ctx := sandbox.WithSessionID(t.Context(), "worker")
	frozen, err := b.WithToolProfileSnapshot(ctx, live.ID)
	testutil.FailErr(t, "freeze profile snapshot", err)

	// Mutating the source slices in place must not alter the frozen snapshot.
	wait[0] = "timer"
	watch[0] = "timer"
	records[0] = recordrelations.ReviewKind
	roots[0] = "r2"

	// Give the live profile full access so any withheld access must come from the frozen snapshot.
	live = sandbox.ToolProfile{
		ID:             "agent",
		Tools:          map[string]bool{"command": true},
		WaitConditions: []string{"http_ready"},
		Records:        []recordrelations.Kind{recordrelations.SessionKind, recordrelations.ReviewKind},
		CommandScope:   recordrelations.CommandScopeRecords,
		RootRelations:  []string{"r1", "r2"},
	}
	reach, ok := b.ProfileRecordsReach(frozen, "worker", live.ID, recordrelations.Topology{})
	if !ok {
		t.Fatal("ProfileRecordsReach returned ok=false")
	}
	if !reach.LoopbackProbe {
		t.Fatal("mutated WaitConditions leaked into frozen snapshot")
	}
	if !reach.Kinds[recordrelations.SessionKind] || reach.Kinds[recordrelations.ReviewKind] {
		t.Fatalf("mutated Records leaked into frozen snapshot: %+v", reach.Kinds)
	}
	if len(reach.RootRelations) != 1 || reach.RootRelations[0] != "r1" {
		t.Fatalf("mutated RootRelations leaked into frozen snapshot: %+v", reach.RootRelations)
	}
}

func TestProfileRecordsReachIntersectsReadinessAcrossCommandAndProbe(t *testing.T) {
	extExec, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	testutil.FailErr(t, "external exec effects", err)
	byCommand := sandbox.ToolProfile{
		ID:             "agent",
		Tools:          map[string]bool{"command": true},
		CommandEffects: extExec,
	}
	byProbe := sandbox.ToolProfile{
		ID:             "agent",
		Tools:          map[string]bool{"wait": true},
		WaitConditions: []string{"http_ready"},
	}
	neither := sandbox.ToolProfile{
		ID:    "agent",
		Tools: map[string]bool{"read": true},
	}

	for _, tc := range []struct {
		name        string
		frozen      sandbox.ToolProfile
		live        sandbox.ToolProfile
		wantCmdExec bool
		wantProbe   bool
	}{
		{"command_then_probe", byCommand, byProbe, false, true},
		{"probe_then_command", byProbe, byCommand, false, true},
		{"command_then_neither", byCommand, neither, false, false},
		{"neither_then_probe", neither, byProbe, false, false},
		{"command_then_command", byCommand, byCommand, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{tc.frozen})
			current := tc.frozen
			b.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
				return []sandbox.ToolProfile{current}
			})
			ctx := sandbox.WithSessionID(t.Context(), "worker")
			frozenCtx, err := b.WithToolProfileSnapshot(ctx, tc.frozen.ID)
			testutil.FailErr(t, "freeze profile", err)
			current = tc.live

			reach, ok := b.ProfileRecordsReach(frozenCtx, "worker", tc.live.ID, recordrelations.Topology{})
			if !ok {
				t.Fatal("ProfileRecordsReach returned ok=false")
			}
			if reach.CommandExecution != tc.wantCmdExec || reach.LoopbackProbe != tc.wantProbe {
				t.Fatalf("reach = {cmd:%v probe:%v}, want {cmd:%v probe:%v}",
					reach.CommandExecution, reach.LoopbackProbe, tc.wantCmdExec, tc.wantProbe)
			}
		})
	}
}
