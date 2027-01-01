package policyfacts

import (
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionOccurrencesPreserveOfferedRecoverySnapshot(t *testing.T) {
	manager := New(nil)
	for _, name := range []string{"ask_user", "secret_generate", "terminal_read", "command_output", "view_image"} {
		for _, offered := range []bool{false, true} {
			names := []string{}
			if offered {
				names = append(names, name)
			}
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names))
			gc := oar.NewGuardContext()
			manager.FillSessionFacts(ctx, gc, &api.Session{ID: "fixture"}, "read", nil)
			if len(gc.ObservationData) != 0 {
				t.Fatal("recovery observations assembled before reference")
			}
			testutil.FailErr(t, "publish recovery fact", gc.Ensure("paintedwolf.can_"+name))
			act, err := oar.ProjectActivation(gc)
			testutil.FailErr(t, "ProjectActivation", err)
			if act["paintedwolf.can_"+name] != offered {
				t.Fatalf("recovery %s did not preserve offered=%v (got %v)", name, offered, act["paintedwolf.can_"+name])
			}
		}
	}
}

func TestMixedRefusalsSeparateTerminalPathsFromRecoveryGrants(t *testing.T) {
	gc := oar.NewGuardContext()
	ObserveConfine(gc, confine.Observation{Applied: true, Refusals: confine.SandboxRefusals{
		Witness: confine.WitnessIncomplete,
		Refusals: []confine.SandboxRefusal{
			{Operation: "file-read-data", Target: "/state/store.db", Layer: confine.FloorReadControlPlane, Recovery: confine.RecoverNone},
			{Operation: "file-read-data", Target: "/credentials/token", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath, Grant: "/credentials/token"},
			{Operation: "file-read-data", Target: "/Users/person/Library/Keychains/login.keychain-db", Layer: confine.FloorReadCredentialStore, Recovery: confine.RecoverCredentialStore, Grant: "/Users/person/Library/Keychains/login.keychain-db"},
			{Operation: "file-write-data", Target: "/state/approvals.yaml", Layer: confine.FloorControlPlane, Recovery: confine.RecoverNone},
			{Operation: "file-write-data", Target: "/workspace/.paintedwolf/recovery/a", Layer: confine.FloorRecoveryStore, Recovery: confine.RecoverNone},
			{Operation: "file-write-data", Target: "/workspace/output.txt", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Grant: "/workspace"},
			{Operation: "file-read-metadata", Target: "/state/store.db", Layer: confine.FloorReadControlPlane, Recovery: confine.RecoverNone},
			{Operation: "file-write-create", Target: "/state/approvals.yaml", Layer: confine.FloorControlPlane, Recovery: confine.RecoverNone},
			{Operation: "file-read-data", Target: "/workspace/notes/a", Layer: confine.FloorPathRule, PathRule: "notes", Recovery: confine.RecoverNone},
			{Operation: "file-write-data", Target: "/workspace/notes/b", Layer: confine.FloorPathRule, PathRule: "notes", Recovery: confine.RecoverNone},
			{Operation: "file-write-create", Target: "/workspace/.agents", Recovery: confine.RecoverNone, ProjectFolder: &confine.ProjectFolderRefusal{}},
			{Operation: "file-write-create", Target: "/workspace/.paintedwolf", Recovery: confine.RecoverNone, CreatesDirectory: true, ProjectFolder: &confine.ProjectFolderRefusal{Made: []string{"/workspace/.paintedwolf", "/workspace/.other"}, UnfinishedClone: "/workspace"}},
		},
	}})
	for _, tc := range []struct {
		name      string
		got, want []string
	}{
		{"read paths", gc.Refusals.RefusedReadPaths, []string{"/credentials/token"}},
		{"write paths", gc.Refusals.RefusedWritePaths, []string{"/workspace/output.txt"}},
		{"terminal reads", gc.Refusals.RefusedTerminalReadPaths, []string{"/state/store.db"}},
		{"terminal writes", gc.Refusals.RefusedTerminalWritePaths, []string{"/state/approvals.yaml"}},
		{"recovery store writes", gc.Refusals.RefusedRecoveryPaths, []string{"/workspace/.paintedwolf/recovery/a"}},
		{"paths a rule denies", gc.Refusals.RefusedRulePaths, []string{"/workspace/notes/b", "/workspace/notes/a"}},
		{"rules that deny", gc.Refusals.RefusedPathRules, []string{"notes"}},
		{"refused project folders", gc.Refusals.RefusedProjectFolders, []string{"/workspace/.agents"}},
		{"made project folders", gc.Refusals.MadeProjectFolders, []string{"/workspace/.paintedwolf", "/workspace/.other"}},
		{"unfinished clones", gc.Refusals.UnfinishedClones, []string{"/workspace"}},
		{"read grants", gc.Refusals.RefusedReadGrants, []string{"/credentials/token"}},
		{"credential store paths", gc.Refusals.RefusedCredentialStorePaths, []string{"/Users/person/Library/Keychains/login.keychain-db"}},
		{"write grants", gc.Refusals.RefusedWriteGrants, []string{"/workspace"}},
	} {
		if !slices.Equal(tc.got, tc.want) {
			t.Errorf("%s=%v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestObserveConfineDropsAncestorMetadataReadGrant(t *testing.T) {
	gc := oar.NewGuardContext()
	ObserveConfine(gc, confine.Observation{Applied: true, Refusals: confine.SandboxRefusals{
		Witness: confine.WitnessKernel,
		Refusals: []confine.SandboxRefusal{
			{Operation: "file-read-metadata", Target: "/Users/person/Library/Keychains", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath, Grant: "/Users/person/Library/Keychains"},
			{Operation: "file-read-metadata", Target: "/Users/person/Library/Keychains/login.keychain-db", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath, Grant: "/Users/person/Library/Keychains/login.keychain-db"},
		},
	}})
	wantPaths := []string{"/Users/person/Library/Keychains", "/Users/person/Library/Keychains/login.keychain-db"}
	if !slices.Equal(gc.Refusals.RefusedReadPaths, wantPaths) {
		t.Fatalf("RefusedReadPaths = %v, want %v", gc.Refusals.RefusedReadPaths, wantPaths)
	}
	wantGrants := []string{"/Users/person/Library/Keychains/login.keychain-db"}
	if !slices.Equal(gc.Refusals.RefusedReadGrants, wantGrants) {
		t.Fatalf("RefusedReadGrants = %v, want %v", gc.Refusals.RefusedReadGrants, wantGrants)
	}
}

// Every post-invoke refusal code carries the observed destination, so a guard
// keyed on any of them can name it.
func TestFailedStagesAreThoseOfAFinishedInvocation(t *testing.T) {
	failed := []string{"devtool --probe"}
	for _, running := range []bool{false, true} {
		gc := &oar.GuardContext{}
		ObserveConfine(gc, confine.Observation{Applied: true, Running: running, FailedStages: failed})
		if got := gc.Execution.FailedStages; (len(got) == 0) != running {
			t.Errorf("running=%t published failed stages %v", running, got)
		}
	}
}

func TestObserveConfinePublishesPostInvokeRefusalData(t *testing.T) {
	gc := oar.NewGuardContext()
	gc.Invocation.Tool = "command"
	ObserveConfine(gc, confine.Observation{Applied: true, Destination: "service.test:8443", Port: 8443})
	want := map[string]any{"tool": "command", "destination": "service.test:8443", "port": "8443"}
	for _, code := range []string{policycode.SandboxBoundaryRefused.String(), policycode.RemotePackageExecutionDestinationDenied.String(), policycode.VerifyUnverifiable.String()} {
		if got := gc.RejectData[code]; !reflect.DeepEqual(got, want) {
			t.Errorf("reject data for %s = %v want %v", code, got, want)
		}
	}
	unapplied := oar.NewGuardContext()
	ObserveConfine(unapplied, confine.Observation{Destination: "service.test"})
	if len(unapplied.RejectData) != 0 {
		t.Fatalf("unapplied boundary published reject data: %v", unapplied.RejectData)
	}
}

func TestTemporaryPathRefusalsPreserveOtherCapabilities(t *testing.T) {
	items := []confine.SandboxRefusal{
		{Operation: "file-read-data", Target: "/key", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath, Grant: "/key"},
		{Operation: "file-write-data", Target: "/work/file", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Grant: "/work"},
		{Operation: "file-write-create", Target: "/tmp/slot", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Grant: "/tmp"},
		{Operation: "file-write-create", Target: "/state/file", Layer: confine.FloorControlPlane, Recovery: confine.RecoverNone},
		{Operation: "file-read-data", Target: "/credential", Layer: confine.FloorReadCredentialStore, Recovery: confine.RecoverCredentialStore},
		{Operation: "network-outbound", Target: "/socket", Recovery: confine.RecoverSocketPath, Grant: "/socket"},
		{Operation: "signal", Target: "pid", Recovery: confine.RecoverProcessControl},
		{Operation: "mount", Target: "device", Recovery: confine.RecoverHostExecution},
		{Operation: "network-bind", Target: "local:127.0.0.1:5301", Recovery: confine.RecoverLocalListen},
		{Operation: "network-outbound", Target: "remote:127.0.0.1:5302", Recovery: confine.RecoverOutboundPort},
		{Operation: "file-read-data", Target: "/state/store", Layer: confine.FloorReadControlPlane, Recovery: confine.RecoverNone},
	}
	for mask := 1; mask < 1<<len(items); mask++ {
		var subset confine.SandboxRefusals
		for i, item := range items {
			if mask&(1<<i) != 0 {
				subset.Refusals = append(subset.Refusals, item)
			}
		}
		gc := oar.NewGuardContext()
		ObserveConfine(gc, confine.Observation{Applied: true, Refusals: subset})
		groups := [][]string{gc.Refusals.RefusedReadGrants, gc.Refusals.OrdinaryWriteGrants, gc.Refusals.OrdinaryWriteGrants, gc.Refusals.RefusedTerminalWritePaths, gc.Refusals.RefusedCredentialStorePaths, gc.Refusals.RefusedSocketPaths, gc.Refusals.RefusedSignals, gc.Refusals.UnsandboxedRefusals, gc.Refusals.RefusedListenPorts, gc.Refusals.RefusedConnectPorts, gc.Refusals.RefusedTerminalReadPaths}
		for i, group := range groups {
			want := mask&(1<<i) != 0
			if i == 1 || i == 2 {
				want = mask&(1<<1|1<<2) != 0
			}
			if (len(group) > 0) != want {
				t.Fatalf("subset %b group %d=%v", mask, i, group)
			}
		}
		hasTemp := mask&(1<<2) != 0
		if slices.Contains(gc.Refusals.RefusedWritePaths, "/tmp/slot") != hasTemp || slices.Contains(gc.Refusals.RefusedWriteGrants, "/tmp") != hasTemp {
			t.Fatalf("published write observation missing from subset %b", mask)
		}
		if slices.Contains(gc.Refusals.OrdinaryWritePaths, "/tmp/slot") != hasTemp || slices.Contains(gc.Refusals.OrdinaryWriteGrants, "/tmp") != hasTemp {
			t.Fatalf("ordinary temporary write observation missing in subset %b", mask)
		}
	}
}

func TestObserveConfinePublishesSSHGitTransportAndGHCredentialStoreFacts(t *testing.T) {
	gc := oar.NewGuardContext()
	gc.Invocation.Tool = "command"
	stamped := confine.AttributeRefusal(confine.Boundary{Applied: true}, confine.RefusalContext{
		Program:         "/usr/local/bin/gh",
		FailedStages:    []string{"GH_HOST=github.com external -- /usr/local/bin/gh api user"},
		SucceededStages: []string{"git status"},
		Refusals: confine.SandboxRefusals{
			Refusals: []confine.SandboxRefusal{
				{Operation: "file-read-data", Target: "/Users/person/Library/Keychains/login.keychain-db", Layer: confine.FloorReadCredentialStore, Recovery: confine.RecoverCredentialStore},
			},
		},
		GitTransports: []confine.GitTransportObservation{
			{ExitCode: 0, Cause: confine.GitTransportCauseEstablished},
			{
				ExitCode:     128,
				Command:      "git push",
				Cause:        confine.GitTransportCauseEndpointDenied,
				Stage:        "policy",
				Destination:  "ssh://127.0.0.1:2222/repo.git",
				Host:         "127.0.0.1",
				Port:         2222,
				PolicyReason: "loopback_port_ungranted",
				ErrorClass:   "denied",
			},
		},
		SSHRecoveries: []confine.SSHRecoveryObservation{
			{Cause: ""},
			{
				Cause:       confine.SSHFailureHostKeyChanged,
				Stage:       "git fetch origin",
				Client:      "git",
				Destination: "github.com:22",
				TrustPath:   "/Users/person/.ssh/known_hosts",
				ProbedPaths: []string{"/Users/person/.ssh/id_ed25519"},
			},
		},
	})
	ObserveConfine(gc, stamped.Observation)
	if !gc.Execution.GHCredentialStoreRefused {
		t.Fatal("expected GHCredentialStoreRefused for failed gh stage with credential store refusal")
	}
	if !gc.Execution.GitTransportLoopbackRetryable || gc.Execution.GitTransportPort != "2222" {
		t.Fatalf("git transport facts = %+v", gc.Execution)
	}
	if gc.Execution.SSHFailureCause != string(confine.SSHFailureHostKeyChanged) || !gc.Execution.SSHClientIsNativeGit || gc.Execution.SSHTrustPath != "/Users/person/.ssh/known_hosts" {
		t.Fatalf("ssh recovery facts = %+v", gc.Execution)
	}
	data := gc.RejectData[policycode.SshHostKeyChanged.String()]
	if data["gh_credential_store_refused"] != true || data["ssh_failure_cause"] != string(confine.SSHFailureHostKeyChanged) || data["git_transport_port"] != "2222" {
		t.Fatalf("reject data = %+v", data)
	}
}

func TestObserveConfineKeepsCredentialRefusalsWithTheirStage(t *testing.T) {
	failed := func(name, process string) confine.Observation {
		facts := confine.RefusalContext{Program: name, FailedStages: []string{"gh api user"}}
		if process != "" {
			facts.Refusals.Refusals = []confine.SandboxRefusal{{
				Operation: "file-read-data", Target: "/credentials", Process: process,
				Recovery: confine.RecoverCredentialStore, Layer: confine.FloorReadCredentialStore,
			}}
		}
		return confine.AttributeRefusal(confine.Boundary{Applied: true}, facts).Observation
	}
	other := failed("other", "other")
	for _, obs := range []confine.Observation{
		other.Merge(failed("gh", "")),
		failed("gh", "").Merge(other),
	} {
		gc := oar.NewGuardContext()
		ObserveConfine(gc, obs)
		if gc.Execution.GHCredentialStoreRefused || len(gc.Refusals.RefusedCredentialStorePaths) == 0 {
			t.Fatalf("cross-stage attribution or missing refusal: %+v", obs)
		}
	}
	// gh reads the store itself or through a helper it starts; either way gh could not read it.
	for _, process := range []string{"gh", "security"} {
		for _, obs := range []confine.Observation{failed("gh", process), other.Merge(failed("/path with spaces/gh", process))} {
			gc := oar.NewGuardContext()
			ObserveConfine(gc, obs)
			if !gc.Execution.GHCredentialStoreRefused {
				t.Fatalf("process %q: lost the credential refusal of a failed gh: %+v", process, obs)
			}
		}
	}
}

func TestObserveConfinePublishesWhatTheHostEndedWithAndWithoutASandbox(t *testing.T) {
	for _, settled := range []confine.Settled{
		{},
		{Ended: osprocess.Ended{Count: 2, Names: []string{"node"}}, Sandboxed: true, AtEnd: true},
		{Ended: osprocess.Ended{Count: 1, Names: []string{"colima"}}, Unsandboxed: true, AtStop: true},
		{Ended: osprocess.Ended{Count: 1}, Unsandboxed: true, AtTimeLimit: true},
	} {
		gc := oar.NewGuardContext()
		ObserveConfine(gc, confine.Observation{Applied: settled.Sandboxed, Settled: settled})
		e := gc.Execution
		got := confine.Settled{
			Ended:     osprocess.Ended{Count: int(e.SettledProcesses), Names: e.SettledPrograms},
			Sandboxed: e.SettledSandboxed, Unsandboxed: e.SettledUnsandboxed,
			AtEnd: e.SettledAtEnd, AtStop: e.SettledAtStop, AtTimeLimit: e.SettledAtTimeLimit,
		}
		if !reflect.DeepEqual(got, settled) {
			t.Errorf("published %+v, want %+v", got, settled)
		}
	}
}

func TestObserveConfineSplitsNamedListenPortsFromAnyPort(t *testing.T) {
	for _, tc := range []struct {
		name      string
		targets   []string
		wantAny   bool
		wantPorts []string
	}{
		{name: "any port only", targets: []string{"local:127.0.0.1:0"}, wantAny: true},
		{name: "named port only", targets: []string{"local:127.0.0.1:8080"}, wantPorts: []string{"8080"}},
		{name: "named and any port", targets: []string{"local:127.0.0.1:0", "local:127.0.0.1:8080"}, wantAny: true, wantPorts: []string{"8080"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refusals []confine.SandboxRefusal
			for _, target := range tc.targets {
				refusals = append(refusals, confine.SandboxRefusal{
					Operation: "network-bind",
					Target:    target,
					Recovery:  confine.RecoverLocalListen,
				})
			}
			gc := oar.NewGuardContext()
			ObserveConfine(gc, confine.Observation{Applied: true, Refusals: confine.SandboxRefusals{Refusals: refusals}})
			if gc.Refusals.RefusedListenAnyPort != tc.wantAny {
				t.Fatalf("RefusedListenAnyPort = %v, want %v", gc.Refusals.RefusedListenAnyPort, tc.wantAny)
			}
			if !slices.Equal(gc.Refusals.RefusedListenPorts, tc.wantPorts) {
				t.Fatalf("RefusedListenPorts = %v, want %v", gc.Refusals.RefusedListenPorts, tc.wantPorts)
			}
			act, err := oar.ProjectActivation(gc)
			testutil.FailErr(t, "ProjectActivation", err)
			if got := act["paintedwolf.refused_capability_families"]; got != int64(1) {
				t.Fatalf("refused_capability_families = %v, want 1", got)
			}
		})
	}
}

func TestObserveConfineRecordsNestedSandboxProcesses(t *testing.T) {
	gc := oar.NewGuardContext()
	ObserveConfine(gc, confine.Observation{Applied: true, Refusals: confine.SandboxRefusals{
		Witness: confine.WitnessKernel,
		Refusals: []confine.SandboxRefusal{
			{Operation: "forbidden-sandbox-reinit", Process: "Helper", Recovery: confine.RecoverNestedSandbox},
			{Operation: "forbidden-sandbox-reinit", Process: "Helper", Recovery: confine.RecoverNestedSandbox},
			{Operation: "file-write-data", Target: "/work/out.txt", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Grant: "/work"},
		},
	}})
	want := []string{"Helper"}
	if !slices.Equal(gc.Refusals.RefusedNestedSandboxProcesses, want) {
		t.Fatalf("RefusedNestedSandboxProcesses = %v, want %v", gc.Refusals.RefusedNestedSandboxProcesses, want)
	}
	act, err := oar.ProjectActivation(gc)
	testutil.FailErr(t, "ProjectActivation", err)
	if got := act["paintedwolf.refused_capability_families"]; got != int64(2) {
		t.Fatalf("refused_capability_families = %v, want 2", got)
	}
}
