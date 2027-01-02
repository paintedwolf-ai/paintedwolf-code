package confine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

const testTag = "0123456789abcdef0123456789abcdef"

func kernelMessage(report string) string {
	return report + "\n" + refusalTagPrefix + testTag
}

func kernelDirectoryMessage(report string) string {
	return report + "\n" + refusalTagPrefix + testTag + " " + refusalDirectoryMarker
}

// The kernel's report grammar yields process, operation, and target; the rule
// message names the action and optional directory creation marker.
func TestParseKernelRefusalReadsTheReportGrammar(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    kernelRefusal
	}{
		{"unix bind", kernelMessage("Sandbox: limactl(4121) deny(1) network-bind /Users/p/.colima/_lima/_networks/user-v2/user-v2_fd.sock"),
			kernelRefusal{PID: 4121, Process: "limactl", Operation: "network-bind", Target: "/Users/p/.colima/_lima/_networks/user-v2/user-v2_fd.sock", Count: 1}},
		{"duplicates", kernelMessage("3 duplicate reports for Sandbox: Python(86295) deny(1) file-write-create /tmp/ro/x"),
			kernelRefusal{PID: 86295, Process: "Python", Operation: "file-write-create", Target: "/tmp/ro/x", Count: 3}},
		{"directory create marker", kernelDirectoryMessage("Sandbox: Python(86295) deny(1) file-write-create /tmp/ro/newdir"),
			kernelRefusal{PID: 86295, Process: "Python", Operation: "file-write-create", Target: "/tmp/ro/newdir", Count: 1, CreatesDirectory: true}},
		{"one duplicate", kernelMessage("1 duplicate report for Sandbox: node(7) deny(1) network-outbound remote:*:443"),
			kernelRefusal{PID: 7, Process: "node", Operation: "network-outbound", Target: "remote:*:443", Count: 1}},
		{"parenthesized process name", kernelMessage("Sandbox: com.example (helper)(99) deny(1) signal"),
			kernelRefusal{PID: 99, Process: "com.example (helper)", Operation: "signal", Count: 1}},
		{"target naming a verdict", kernelMessage("Sandbox: sh(5) deny(1) file-write-data /tmp/a) deny(1) b"),
			kernelRefusal{PID: 5, Process: "sh", Operation: "file-write-data", Target: "/tmp/a) deny(1) b", Count: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseKernelRefusal(tc.message)
			tc.want.Tag = testTag
			if !ok || got != tc.want {
				t.Fatalf("parse = %+v ok=%v, want %+v", got, ok, tc.want)
			}
		})
	}
}

// A report the kernel cut at its size limit keeps its process for
// attribution and drops the grant its partial target cannot name.
func TestTruncatedReportNamesItsProcessNotAGrant(t *testing.T) {
	long := "/Users/p/" + strings.Repeat("d", 40)
	got, ok := parseKernelRefusal("Sandbox: touch(812) deny(1) file-write-create " + long + truncatedReportSuffix)
	if !ok || !got.Truncated || got.CreatesDirectory || got.Tag != "" || got.PID != 812 || got.Target != long {
		t.Fatalf("truncated report = %+v ok=%v", got, ok)
	}
	rules, _ := projectRules(t)
	if r := routeRefusal(rules, got.Operation, got.Target, true); r.Recovery != RecoverNone || r.Grant != "" || r.Target != long+truncatedReportSuffix {
		t.Fatalf("truncated write routed to %+v", r)
	}
	if r := routeRefusal(rules, "network-bind", long, true); r.Recovery != RecoverHostExecution {
		t.Fatalf("truncated unix listener routed to %+v", r)
	}
}

// A report no tagged rule wrote names no action.
func TestParseKernelRefusalRequiresTheActionTag(t *testing.T) {
	for _, message := range []string{
		"Sandbox: sh(5) deny(1) file-write-data /tmp/a",
		"Sandbox: sh(5) deny(1) file-write-data /tmp/a\nsome other rule message",
		"Sandbox: sh(5) deny(1) file-write-data /tmp/a\n" + refusalTagPrefix + "not-hex",
		"Sandbox: sh(5) deny(1) file-write-create /tmp/a\n" + refusalTagPrefix + testTag + " unknown",
		"sandboxd: sh(5) deny(1) file-write-data /tmp/a\n" + refusalTagPrefix + testTag,
	} {
		if got, ok := parseKernelRefusal(message); ok {
			t.Fatalf("parsed %q as %+v", message, got)
		}
	}
}

func streamJSON(t *testing.T, ev streamEvent) []byte {
	t.Helper()
	line, err := json.Marshal(ev)
	testutil.FailErr(t, "encode stream event", err)
	return line
}

// Only the kernel's sandbox extension writes refusal reports, and only this
// process writes the host's markers.
func TestParseStreamLineAuthenticatesTheWriter(t *testing.T) {
	report := kernelMessage("Sandbox: sh(5) deny(1) file-write-data /tmp/a")
	kernel := streamEvent{
		EventType: "logEvent", EventMessage: report, ProcessImagePath: "/kernel",
		SenderImagePath: "/System/Library/Extensions" + sandboxSenderSuffix,
	}
	if line, ok := parseStreamLine(streamJSON(t, kernel), 42); !ok || line.refusal.Tag != testTag {
		t.Fatalf("kernel report not delivered: %+v", line)
	}
	forged := kernel
	forged.ProcessImagePath, forged.SenderImagePath = "/usr/bin/logger", "/usr/bin/logger"
	if line, ok := parseStreamLine(streamJSON(t, forged), 42); ok {
		t.Fatalf("a userspace message passed as a kernel report: %+v", line)
	}

	mark := streamEvent{EventType: "logEvent", EventMessage: refusalMarkPrefix + "n1", ProcessID: 42}
	if line, ok := parseStreamLine(streamJSON(t, mark), 42); !ok || line.mark != "n1" {
		t.Fatalf("own marker not delivered: %+v", line)
	}
	if line, ok := parseStreamLine(streamJSON(t, mark), 43); ok {
		t.Fatalf("another process's marker was accepted: %+v", line)
	}
	if line, ok := parseStreamLine(streamJSON(t, streamEvent{EventType: "lossEvent"}), 42); !ok || !line.lost {
		t.Fatalf("dropped messages went unreported: %+v", line)
	}
	if _, ok := parseStreamLine([]byte(`Filtering the log data using "..."`), 42); ok {
		t.Fatal("the stream's banner parsed as an event")
	}
}

func projectRules(t *testing.T) (FilesystemRules, string) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	rules, err := filesystemRules(Confinement{Roots: []string{project}})
	testutil.FailErr(t, "build rules", err)
	return rules, project
}

// A refused path takes the layer the rendered rules place it in, and that
// layer's recovery names the grant; a path the rules admit has no recovery.
func TestFilesystemRefusalsFollowTheRenderedRules(t *testing.T) {
	rules, project := projectRules(t)
	configDir := os.Getenv("LYCAON_CONFIG_DIR")
	for _, tc := range []struct {
		operation, target string
	}{
		{"file-write-create", "/opt/example-tool/cache/state.json"},
		{"file-write-data", filepath.Join(project, "AGENTS.md")},
		{"file-write-unlink", filepath.Join(configDir, "store.db")},
		{"file-read-data", filepath.Join(configDir, "api.token")},
		{"file-write-data", filepath.Join(project, "main.go")},
	} {
		got := routeRefusal(rules, tc.operation, tc.target, false)
		verdict := rules.Verdict(operationAccess(tc.operation), tc.target)
		switch {
		case verdict.Allowed:
			if got.Recovery != RecoverNone || got.Layer != "" {
				t.Fatalf("%s %s: admitted path routed to %+v", tc.operation, tc.target, got)
			}
		case verdict.Layer.Recovery().Terminal():
			if got.Recovery != RecoverNone || got.Grant != "" || got.Layer != verdict.Layer {
				t.Fatalf("%s %s: terminal layer %s routed to %+v", tc.operation, tc.target, verdict.Layer, got)
			}
		default:
			want := verdict.Layer.Recovery()
			if string(got.Recovery) != want.Capability || got.Grant != want.GrantPath(tc.target, rules.roots...) {
				t.Fatalf("%s %s: routed to %+v, want %s %s", tc.operation, tc.target, got, want.Capability, want.GrantPath(tc.target, rules.roots...))
			}
		}
	}
	if got := routeRefusal(rules, "file-write-create", "/opt/example-tool/cache/state.json", false); got.Recovery != RecoverWriteRoot || got.Grant != "/opt/example-tool/cache/state.json" {
		t.Fatalf("outside write roots routed to %+v", got)
	}
}

// Refused agent-policy paths report the refused path itself (D22).
func TestRefusedAgentPolicyNamesTheRefusedPath(t *testing.T) {
	rules, project := projectRules(t)
	skills := filepath.Join(project, ".agents", "skills")
	existing := filepath.Join(skills, "review", "SKILL.md")
	testutil.FailErr(t, "create skill", os.MkdirAll(filepath.Dir(existing), 0o755))
	newSkill := filepath.Join(skills, "ship", "SKILL.md")
	for _, tc := range []struct {
		name, target, grant string
	}{
		{"edit an existing skill", existing, existing},
		{"create a skill", newSkill, newSkill},
		{"instructions", filepath.Join(project, "docs", "AGENTS.md"), filepath.Join(project, "docs", "AGENTS.md")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := routeRefusal(rules, "file-write-create", tc.target, false)
			if got.Recovery != RecoverWriteRoot || got.Grant != tc.grant {
				t.Fatalf("routed to %+v, want write_root %s", got, tc.grant)
			}
		})
	}
}

func TestNetworkAndProcessRefusalsRouteToTheirCapability(t *testing.T) {
	rules, _ := projectRules(t)
	for _, tc := range []struct {
		operation, target string
		recovery          RefusalRecovery
		grant, port       string
	}{
		{"network-outbound", "/var/run/docker.sock", RecoverSocketPath, "/var/run/docker.sock", ""},
		{"network-outbound", "/run/user/1000/bus", RecoverCredentialStore, "/run/user/1000/bus", ""},
		{"network-outbound", "/var/run/mDNSResponder", RecoverNone, "", ""},
		{"network-outbound", "/private/var/run/mDNSResponder", RecoverNone, "", ""},
		{"network-outbound", "/run/nscd/socket", RecoverNone, "", ""},
		{"network-outbound", "/var/run/nscd/socket", RecoverNone, "", ""},
		{"network-outbound", "/Users/p/repo/.git/fsmonitor--daemon.ipc", RecoverNone, "", ""},
		{"network-outbound", "/Users/p/repo/.git/worktrees/w1/fsmonitor--daemon.ipc", RecoverNone, "", ""},
		{"network-outbound", "fsmonitor--daemon.ipc", RecoverNone, "", ""},
		{"file-write-create", "/proc/12/coredump_filter", RecoverNone, "", ""},
		{"file-write-create", "/tmp/hsperfdata_runner/12", RecoverNone, "", ""},
		{"file-write-create", "/tmp/hsperfdata_runner", RecoverNone, "", ""},
		{"file-write-create", "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_xcodebuild_8xOL3i", RecoverNone, "", ""},
		{"file-write-create", "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_other_8xOL3i", RecoverNone, "", ""},
		{"file-write-create", "/proc/12/mem", RecoverWriteRoot, "/proc/12/mem", ""},
		{"file-write-create", "/tmp/hsperfdata_runner/escape/file", RecoverWriteRoot, "/tmp/hsperfdata_runner/escape/file", ""},
		{"file-write-create", "/tmp/pw-temp-location-1", RecoverWriteRoot, "/tmp/pw-temp-location-1", ""},
		{"network-outbound", "remote:*:5432", RecoverOutboundPort, "", "5432"},
		{"network-bind", "local:*:8080", RecoverLocalListen, "", "8080"},
		{"network-bind", "/Users/p/.colima/_lima/_networks/user-v2/user-v2_fd.sock", RecoverHostExecution, "", ""},
		{"signal", "", RecoverProcessControl, "", ""},
		{"network-outbound", "/private/var/run/syslog", RecoverNone, "", ""},
		{"iokit-open", "AppleVirtIOService", RecoverHostExecution, "", ""},
		{"mach-lookup", "com.apple.system.powerd", RecoverHostExecution, "", ""},
	} {
		got := routeRefusal(rules, tc.operation, tc.target, false)
		if got.Recovery != tc.recovery || got.Grant != tc.grant || got.Port() != tc.port {
			t.Fatalf("%s %s routed to %+v (port %q), want %s %q port %q",
				tc.operation, tc.target, got, got.Port(), tc.recovery, tc.grant, tc.port)
		}
	}
}

// Every deny rule of a bound confinement carries the action's tag, so no
// refusal the profile makes goes unattributed; an unbound one carries none.
func TestBoundProfileTagsEveryDenyRule(t *testing.T) {
	_, project := projectRules(t)
	c := Confinement{Roots: []string{project}, Network: NetworkDeny, actionBinding: actionBinding{refusalTag: testTag}}
	profile, err := BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build tagged profile", err)
	tag := `(with message "` + refusalTagPrefix + testTag + `")`
	dirTag := `(with message "` + refusalTagPrefix + testTag + " " + refusalDirectoryMarker + `")`
	blocks := strings.Split(profile, "\n(")
	denies, dirDenies := 0, 0
	for _, block := range blocks {
		trimmed := strings.TrimPrefix(block, "(")
		if !strings.HasPrefix(trimmed, "deny ") {
			continue
		}
		denies++
		if strings.HasPrefix(trimmed, "deny file-write-create") && !strings.Contains(trimmed, "(require-not (vnode-type DIRECTORY))") {
			dirDenies++
			if !strings.Contains(block, dirTag) {
				t.Fatalf("directory-create deny rule carries no directory marker:\n(%s", block)
			}
			continue
		}
		if !strings.Contains(block, tag) {
			t.Fatalf("deny rule carries no action tag:\n(%s", block)
		}
	}
	if denies < 2 || dirDenies < 2 {
		t.Fatalf("profile rendered %d deny rules (%d directory-create):\n%s", denies, dirDenies, profile)
	}

	c.refusalTag = ""
	untagged, err := BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build untagged profile", err)
	if strings.Contains(untagged, "with message") {
		t.Fatalf("unbound profile carries a tag:\n%s", untagged)
	}
}

func TestSandboxRefusalsGrants(t *testing.T) {
	keychains := filepath.Join(t.TempDir(), "Keychains")
	testutil.FailErr(t, "create keychains dir", os.MkdirAll(keychains, 0o700))
	loginDB := filepath.Join(keychains, "login.keychain-db")

	repo := filepath.Join(t.TempDir(), "repo")
	repoSub := filepath.Join(repo, "sub")
	testutil.FailErr(t, "create repo sub", os.MkdirAll(repoSub, 0o700))
	dotenv := filepath.Join(repo, ".env")
	agents := filepath.Join(repo, "AGENTS.md")

	for _, tc := range []struct {
		name     string
		access   FilesystemAccess
		refusals []SandboxRefusal
		want     []string
	}{
		{
			name:   "credential capability is not an ordinary read-path grant",
			access: AccessRead,
			refusals: []SandboxRefusal{
				{Operation: "file-read-data", Target: loginDB, Layer: FloorReadCredentialStore, Recovery: RecoverCredentialStore, Grant: loginDB},
			},
			want: []string{},
		},
		{
			name:   "keychain traversal metadata on ancestor drops ancestor grant",
			access: AccessRead,
			refusals: []SandboxRefusal{
				{Operation: "file-read-metadata", Target: "/Users/person/Library/Keychains", Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: "/Users/person/Library/Keychains"},
				{Operation: "file-read-metadata", Target: "/Users/person/Library/Keychains/login.keychain-db", Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: "/Users/person/Library/Keychains/login.keychain-db"},
			},
			want: []string{"/Users/person/Library/Keychains/login.keychain-db"},
		},
		{
			name:   "existing directory metadata traversal still yields exact child grant",
			access: AccessRead,
			refusals: []SandboxRefusal{
				{Operation: "file-read-metadata", Target: keychains, Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: keychains},
				{Operation: "file-read-metadata", Target: loginDB, Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: loginDB},
			},
			want: []string{loginDB},
		},
		{
			name:   "directory file-read-data refusal preserves directory grant",
			access: AccessRead,
			refusals: []SandboxRefusal{
				{Operation: "file-read-metadata", Target: keychains, Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: keychains},
				{Operation: "file-read-data", Target: keychains, Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: keychains},
				{Operation: "file-read-metadata", Target: loginDB, Layer: FloorReadKeyMaterial, Recovery: RecoverReadPath, Grant: loginDB},
			},
			want: []string{keychains},
		},
		{
			name:   "cross-layer write grants stay distinct while same-layer directory covers child",
			access: AccessWrite,
			refusals: []SandboxRefusal{
				{Operation: "file-write-create", Target: filepath.Join(repo, "out.txt"), Layer: FloorOutsideWriteRoots, Recovery: RecoverWriteRoot, Grant: repo},
				{Operation: "file-write-create", Target: filepath.Join(repoSub, "nested.txt"), Layer: FloorOutsideWriteRoots, Recovery: RecoverWriteRoot, Grant: repoSub},
				{Operation: "file-write-data", Target: dotenv, Layer: FloorProtected, Recovery: RecoverWriteRoot, Grant: dotenv},
				{Operation: "file-write-data", Target: agents, Layer: FloorAgentPolicy, Recovery: RecoverWriteRoot, Grant: agents},
			},
			want: []string{repo, dotenv, agents},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (SandboxRefusals{Refusals: tc.refusals}).Grants(tc.access)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("Grants(%s) = %v, want %v", tc.access, got, tc.want)
			}
		})
	}
}

func TestProtectedFileRefusalOffersOnlyTheExactDataAccess(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	path := filepath.Join(state, "fixture.txt")
	testutil.FailErr(t, "write protected fixture", os.WriteFile(path, nil, 0o600))
	rules, err := filesystemRules(Confinement{})
	testutil.FailErr(t, "build rules", err)
	for _, item := range []struct {
		operation string
		recovery  RefusalRecovery
	}{
		{"file-read-data", RecoverReadPath},
		{"file-write-data", RecoverWriteRoot},
		{"file-write-unlink", RecoverNone},
	} {
		got := routeRefusal(rules, item.operation, path, false)
		if got.Recovery != item.recovery {
			t.Fatalf("%s recovery = %+v, want %s", item.operation, got, item.recovery)
		}
		if item.recovery != RecoverNone && (got.Grant != path || got.ControlPlaneSubject != ControlPlaneStateTree) {
			t.Fatalf("%s did not retain the exact protected target: %+v", item.operation, got)
		}
	}
	if got := routeRefusal(rules, "file-read-data", state, false); got.Recovery != RecoverNone {
		t.Fatalf("directory access offered a review: %+v", got)
	}
	if got := routeRefusal(rules, "file-read-data", path, true); got.Grant != "" || got.ControlPlaneSubject != "" {
		t.Fatalf("truncated path offered a review: %+v", got)
	}
}

func TestCredentialStoreRefusalsRouteToCredentialStoreCapability(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve home", err)
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf"))
	stores := OSCredentialStores{Paths: []string{"~/Library/Keychains/", "~/.local/share/keyrings/", "~/.local/share/kwalletd/"}}
	t.Cleanup(installKeyMaterial(t, KeyMaterial{Paths: []string{"~/.ssh/", "~/Library/Keychains/", "~/.local/share/keyrings/", "~/.local/share/kwalletd/"}, OSStores: stores}))

	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	rules, err := filesystemRules(Confinement{Roots: []string{project}})
	testutil.FailErr(t, "build rules", err)

	for _, target := range []string{
		filepath.Join(home, "Library", "Keychains", "login.keychain-db"),
		filepath.Join(home, ".local", "share", "keyrings", "login.keyring"),
		filepath.Join(home, ".local", "share", "kwalletd", "kdewallet.kwl"),
	} {
		got := routeRefusal(rules, "file-read-data", target, false)
		if got.Recovery != RecoverCredentialStore || got.Layer != FloorReadCredentialStore {
			t.Fatalf("read refusal on %s routed to %+v, want RecoverCredentialStore / FloorReadCredentialStore", target, got)
		}
	}

	sshKey := filepath.Join(home, ".ssh", "id_ed25519")
	gotSSH := routeRefusal(rules, "file-read-data", sshKey, false)
	if gotSSH.Recovery != RecoverReadPath || gotSSH.Layer != FloorReadKeyMaterial {
		t.Fatalf("read refusal on %s routed to %+v, want RecoverReadPath / FloorReadKeyMaterial", sshKey, gotSSH)
	}
}

func TestRefusalFeedMarksOwnSocketRawPathRefusal(t *testing.T) {
	const sockPath = "/tmp/scratch/app.sock"
	wantRef, _ := SocketEndpointReferences(sockPath)
	feed := newRefusalFeed(FilesystemRules{})
	feed.ownSockets = map[string]string{sockPath: wantRef}
	feed.record(kernelRefusal{
		Operation: "network-outbound",
		Target:    sockPath,
		Process:   "curl",
		Count:     1,
	})
	snap := feed.snapshot()
	if len(snap.Refusals) != 1 {
		t.Fatalf("refusals = %+v, want 1", snap.Refusals)
	}
	got := snap.Refusals[0]
	if got.Recovery != RecoverSocketPath || !got.OwnSocketReferenceAvailable || got.OwnSocketReference != wantRef {
		t.Fatalf("got refusal = %+v, want OwnSocketReferenceAvailable=true OwnSocketReference=%q", got, wantRef)
	}
}

func TestOwnSocketsDoNotCountAgainstMaxSocketGrants(t *testing.T) {
	var c Confinement
	c.OwnSockets = make([]OwnSocket, MaxSocketGrants+1)
	for i := range c.OwnSockets {
		c.OwnSockets[i] = OwnSocket{Path: "/tmp/scratch/s-" + string(rune('a'+i)) + ".sock"}
	}
	validated, err := validateProfileInputs(c)
	if err != nil {
		t.Fatalf("validateProfileInputs with %d own sockets failed: %v", len(c.OwnSockets), err)
	}
	if len(validated.OwnSockets) != MaxSocketGrants+1 || len(validated.SocketGrants) != 0 {
		t.Fatalf("validated OwnSockets=%d SocketGrants=%d", len(validated.OwnSockets), len(validated.SocketGrants))
	}
}

func TestSandboxRefusalsMergePreservesOwnSocketAndPeerRefusal(t *testing.T) {
	const sockPath = "/tmp/scratch/app.sock"
	wantRef, _ := SocketEndpointReferences(sockPath)
	a := SandboxRefusals{
		Witness: WitnessKernel,
		Refusals: []SandboxRefusal{{
			Operation:                   "network-outbound",
			Target:                      sockPath,
			Count:                       1,
			Recovery:                    RecoverSocketPath,
			Grant:                       sockPath,
			OwnSocketReferenceAvailable: true,
			OwnSocketReference:          wantRef,
		}},
	}
	b := SandboxRefusals{
		Witness: WitnessKernel,
		Refusals: []SandboxRefusal{{
			Operation:   "network-outbound",
			Target:      sockPath,
			Count:       1,
			Recovery:    RecoverSocketPath,
			Grant:       sockPath,
			PeerRefusal: socketref.PeerRefusalNotOwned,
		}},
	}
	merged := a.Merge(b)
	if len(merged.Refusals) != 2 {
		t.Fatalf("merged = %+v, want 2 distinct refusals", merged.Refusals)
	}
	if !slices.ContainsFunc(merged.Refusals, func(r SandboxRefusal) bool { return r.OwnSocketReferenceAvailable && r.OwnSocketReference == wantRef }) {
		t.Fatalf("merged lost own socket reference fact: %+v", merged.Refusals)
	}
	if !slices.ContainsFunc(merged.Refusals, func(r SandboxRefusal) bool { return r.PeerRefusal == socketref.PeerRefusalNotOwned }) {
		t.Fatalf("merged lost peer refusal reason: %+v", merged.Refusals)
	}
}

// A catalog entry covers what it names and nothing beside, above or below it.
func TestHarmlessRefusalCoversOnlyItsTargets(t *testing.T) {
	const document = `version: 1
refusals:
  - reason: r
    operation: op
    targets: [/a.b/c, /n/<number>/x, /p/pre_*, "**/any.name"]
`
	catalog, err := parseHarmlessRefusals([]byte(document))
	testutil.FailErr(t, "parse", err)
	for target, covered := range map[string]bool{
		"/a.b/c": true, "/n/12/x": true, "/p/pre_1": true, "any.name": true, "/d/e/any.name": true,
		"": false, "/a.b/c/d": false, "/a.b": false, "/aXb/c": false, "/n/1a/x": false, "/n//x": false,
		"/p/pre_": false, "/p/pre_1/below": false, "/x/p/pre_1": false, "xany.name": false,
		"any.name/below": false, "/a.b/c\n": false,
	} {
		if got := catalog.covers("op", target); got != covered {
			t.Errorf("covers(%q) = %v", target, got)
		}
		if catalog.covers("other", target) {
			t.Errorf("another operation covers %q", target)
		}
	}
}

func TestHarmlessRefusalsRejectUnclearEntries(t *testing.T) {
	const head = "version: 1\nrefusals:\n  - "
	for name, document := range map[string]string{
		"version":       "version: 2\nrefusals: []\n",
		"no reason":     head + "operation: op\n    targets: [/a]\n",
		"no operation":  head + "reason: r\n    targets: [/a]\n",
		"no target":     head + "reason: r\n    operation: op\n",
		"relative":      head + "reason: r\n    operation: op\n    targets: [a/b]\n",
		"everything":    head + "reason: r\n    operation: op\n    targets: [\"**/\"]\n",
		"inner any":     head + "reason: r\n    operation: op\n    targets: [/a/**/b]\n",
		"unknown field": head + "reason: r\n    operation: op\n    targets: [/a]\n    allow: true\n",
	} {
		if _, err := parseHarmlessRefusals([]byte(document)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Only the kernel's report of a tagged listener rule says that an action
// listens, and it reaches that action alone, once per port.
func TestListenReportsReachTheirAction(t *testing.T) {
	watch := &refusalWatchT{feeds: map[string]*refusalFeed{}, lineages: map[string]*refusalFeed{}, probes: map[string]*refusalProbe{}, state: watchLive}
	feed, other := watch.register(testTag, FilesystemRules{}), watch.register(strings.Repeat("f", refusalTagBytes*2), FilesystemRules{})
	deliver := func(message string) {
		t.Helper()
		if line, ok := parseStreamLine(streamJSON(t, streamEvent{
			EventType: "logEvent", EventMessage: message, ProcessImagePath: "/kernel", SenderImagePath: "/System/Library/Extensions" + sandboxSenderSuffix,
		}), os.Getpid()); ok {
			watch.deliver(line)
		}
	}
	report := func(port string) string {
		return "Sandbox: Python(91) allow network-inbound local:*:" + port + "\n" + refusalTagPrefix + testTag + " " + listenMarker + port
	}
	told := 0
	deliver(report("8000"))
	feed.onListening(func() { told++ })
	other.onListening(func() { t.Error("another action was told of a listener") })
	deliver(report("9000"))
	deliver("2 duplicate reports for " + report("9000"))
	for _, message := range []string{
		report("0"), report("70000"), report("http"),
		"Sandbox: Python(91) deny(1) network-inbound local:*:7000\n" + refusalTagPrefix + testTag + " " + listenMarker + "7000",
		"Sandbox: Python(91) allow network-inbound local:*:7000\n" + refusalTagPrefix + testTag,
	} {
		deliver(message)
	}
	if told != 3 || !slices.Equal(feed.listening, []uint16{8000, 9000}) || len(feed.snapshot().Refusals) != 0 {
		t.Fatalf("told %d times of ports %v, refusals %+v", told, feed.listening, feed.snapshot().Refusals)
	}
}

func TestNoQuestionWhoseYesCannotHelp(t *testing.T) {
	project := t.TempDir()
	viewDenied := filepath.Join(t.TempDir(), "view-backing")
	deniedByRule := filepath.Join(project, "locked", "secret.txt")
	rules, err := filesystemRules(Confinement{
		Roots:         []string{project},
		ReadDenyPaths: []string{"/private/var/folders/0k/x/T", "/tmp/work"},
		PathRules: []pathrule.Rule{
			{Below: project, Pattern: "locked/**", Named: "locked/**", Asks: true},
			{Below: project, Pattern: "locked/secret.txt", Named: "locked/secret.txt", Asks: false},
		},
		View: ViewBoundary{
			DeniedPaths:         []string{viewDenied},
			DeniedLoopbackPorts: []uint16{2049},
		},
	})
	if err != nil {
		t.Fatalf("filesystemRules: %v", err)
	}
	if IsOneUseTempPath(filepath.Join(project, "notes (deleted)")) {
		t.Fatal("IsOneUseTempPath must not refuse a path ending in ' (deleted)' by name alone")
	}
	for _, tc := range []struct {
		name       string
		operation  string
		target     string
		wantRec    RefusalRecovery
		wantOneUse bool
	}{
		{"one-use temp write (rust build)", "file-write-create", "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_cargo_a1b2c3", RecoverNone, true},
		{"one-use temp write (python save)", "file-write-create", "/var/folders/ab/cd/T/TemporaryItems/NSIRD_python3_z9y8x7", RecoverNone, true},
		{"deleted write target", "file-write-data", "/tmp/work/file (deleted)", RecoverNone, true},
		{"raw disk write", "file-write-data", "/dev/disk0", RecoverNone, false},
		{"view-denied write target", "file-write-data", filepath.Join(viewDenied, "secret.txt"), RecoverNone, false},
		{"user deny path rule holds despite overlapping ask rule", "file-write-data", deniedByRule, RecoverNone, false},
		{"user ask path rule without deny rule still asks", "file-write-data", filepath.Join(project, "locked", "open.txt"), RecoverWriteRoot, false},
		{"one-use temp read", "file-read-data", "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_node_123456", RecoverNone, true},
		{"deleted read target", "file-read-data", "/tmp/work/read (deleted)", RecoverNone, true},
		{"boundary-denied loopback port", "network-outbound", "remote:127.0.0.1:2049", RecoverNone, false},
		{"zero port outbound", "network-outbound", "remote:127.0.0.1:0", RecoverNone, false},
		{"ordinary outbound port still asks", "network-outbound", "remote:127.0.0.1:5432", RecoverOutboundPort, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := routeRefusal(rules, tc.operation, tc.target, false)
			if got.Recovery != tc.wantRec {
				t.Fatalf("routeRefusal(%q, %q) = %+v, want recovery %q", tc.operation, tc.target, got, tc.wantRec)
			}
			if got.OneUseTempPath != tc.wantOneUse {
				t.Fatalf("routeRefusal(%q, %q).OneUseTempPath = %v, want %v", tc.operation, tc.target, got.OneUseTempPath, tc.wantOneUse)
			}
			if tc.wantRec == RecoverNone && got.Grant != "" {
				t.Fatalf("routeRefusal(%q, %q) kept grant %q on RecoverNone", tc.operation, tc.target, got.Grant)
			}
		})
	}
}
