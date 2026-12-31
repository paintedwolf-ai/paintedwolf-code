package invariants_test

import (
	"go/build"
	"path"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

// Each owner must reserve before it opens. Keep both operations present
// in both trees so a missing operation cannot satisfy the negative case.
func TestDescriptorAdmissionOrder(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		dir, owner, reserve, open, platform string
	}{
		{"pathnotice", "kernel.add", "descriptors.TryAcquire", "os.OpenFile(\"probe\", 0, 0)", "darwin"},
		{"pathnotice", "newKernel", "descriptors.TryAcquire", "unix.InotifyInit1", "linux"},
		{"scratch", "backingStore.open", "descriptors.TryAcquire", "OpenAnonymous", ""},
		{"sourcecatalog", "newStructuralScanDirectoryCache", "descriptors.TryAcquire", "openStructuralScanCacheRootFile", ""},
		{"sourcecatalog", "structuralScanDirectoryCache.remember", "descriptors.TryAcquire", "duplicateStructuralScanDirectoryFile", ""},
		{"repochange", "admitFSEventStream", "descriptors.TryAcquire", "startFSEventStreamPaths", "fsevents"},
		{"repochange", "fsnotifyMux.subscribe", "descriptors.TryAcquire", "newBackendStream", "fsnotify"},
		{"session/store", "sqlTurns.SettleTurnWithHandoff", "acquireTurnStorage", "finishTurnSQL", ""},
		{"session/store", "publishModelOutput", "acquireTurnStorage", "publish", ""},
		{"db", "boundedConnector.Connect", "descriptors.TryAcquire", "connector.Connect(nil)", ""},
		{"exec", "StartPTY", "pipelineLease", "newRunGuard", ""},
		{"exec", "StartPipelineAsync", "pipelineLease", "openStdin", ""},
		{"exec", "runPipeline", "pipelineLease", "openStdin", ""},
		{"descriptors", "Controller.listen", "TryAcquire", "net.Listen(\"tcp\", \":0\")", ""},
		{"descriptors", "listener.Accept", "tryLocked", "socket.Accept()", ""},
		{"descriptors", "ListenUnix", "TryAcquire", "open", ""},
		{"descriptors", "UnixListener.AcceptUnix", "Acquire", "socket.AcceptUnix()", ""},
		{"socketref", "Open", "descriptors.TryAcquire", "openNative", "unix"},
		{"socketref", "startDatagramEndpoint", "descriptors.TryAcquire", "net.ListenUnixgram(\"unixgram\", nil)", "unix"},
		{"socketref", "descriptorCustody.read", "descriptors.TryAcquire", "unix.Recvmsg", "unix"},
		{"confine/linuxsandbox/sessionipc", "Registry.Channel", "descriptors.TryAcquire", "unix.Openat2", "linux"},
		{"confine", "socketCommandFiles", "descriptors.TryAcquire", "socketref.Duplicate", "linux"},
		{"hostpower", "platformInhibitor.Acquire", "descriptors.TryAcquire", "acquire", "linux"},
		{"gitexec", "sessionAgentSocket", "descriptors.TryAcquire", "linuxbus.ConnectSession", "linux"},
		{"descriptors", "Controller.Dial", "TryAcquire", "next", ""},
	} {
		// The native macOS watch needs cgo; every other build uses fsnotify.
		native := runtime.GOOS == "darwin" && build.Default.CgoEnabled
		if row.platform == "fsevents" && !native || row.platform == "fsnotify" && native {
			continue
		}
		if (row.platform == "linux" || row.platform == "darwin") && runtime.GOOS != row.platform || row.platform == "unix" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			continue
		}
		t.Run(row.owner, func(t *testing.T) {
			t.Parallel()
			tc := descriptorOrderCase(row.dir, row.owner, row.reserve, row.open)
			tc.checkKey(t, forbiddencalls.Family, row.owner)
		})
	}
}

func descriptorOrderCase(dir, owner, reserve, open string) argumentCase {
	support := make(map[string]string)
	source := "package " + path.Base(dir) + "\n"
	var declarations string
	for _, target := range []string{reserve, open} {
		pkg, name, imported := strings.Cut(target, ".")
		switch pkg {
		case "net", "os":
			source += "import \"" + pkg + "\"\n"
		case "socket":
			source += "import \"net\"\n"
			if name == "Accept()" {
				declarations += "var socket net.Listener\n"
			} else {
				declarations += "var socket *net.UnixListener\n"
			}
		case "connector":
			source += "import \"database/sql/driver\"\n"
			declarations += "var connector driver.Connector\n"
		case "unix":
			source += "import \"golang.org/x/sys/unix\"\n"
			support["lycaon/go.mod"] = invariantstest.FixtureModule + "\nrequire golang.org/x/sys v0.0.0\nreplace golang.org/x/sys => ./unixstub\n"
			support["lycaon/unixstub/go.mod"] = "module golang.org/x/sys\n\ngo 1.26\n"
			support["lycaon/unixstub/unix/sys.go"] = "package unix\nfunc " + name + "() {}\n"
		case "open", "next", "publish":
			declarations += "var " + target + " func()\n"
		default:
			if imported {
				source += "import \"github.com/lycaon/lycaon/internal/" + pkg + "\"\n"
				support["lycaon/internal/"+pkg+"/api.go"] = "package " + pkg + "\nfunc " + name + "() {}\n"
			} else {
				declarations += "func " + target + "() {}\n"
			}
		}
	}
	fn := owner
	if recv, method, ok := strings.Cut(owner, "."); ok {
		declarations += "type " + recv + " struct{}\n"
		fn = "(" + recv + ") " + method
	}
	source += declarations
	if !strings.HasSuffix(open, ")") {
		open += "()"
	}
	reserve += "()"
	return argumentCase{
		"descriptor-open-after-admission-" + strings.ReplaceAll(owner, ".", "-"),
		"internal/" + dir + "/probe.go", source + "func " + fn + "() { $ }\n",
		open + "; " + reserve, reserve + "; " + open, strings.Count(source, "\n") + 1, support,
	}
}

func TestAdmissionAndRuntimeBoundaries(t *testing.T) {
	t.Parallel()
	const (
		file   = "internal/app/probe.go"
		pipe   = "internal/exec/pipeline.go"
		bridge = "internal/pythonhttp/guest_http_adapter.go"
		proof  = "internal/pythonruntime/manifest.go"
	)
	for _, row := range []struct {
		tc    argumentCase
		key   string
		owner bool
	}{
		{argumentCase{
			"catalog-sqlite-opens-use-admission", "internal/sourcecatalog/open.go",
			"package sourcecatalog\nimport db \"database/sql\"\nfunc probe() { _ = db.$ }\n",
			"Open", "Drivers", 3, map[string]string{
				"lycaon/internal/db/open.go": "package db\nfunc OpenCatalog() {}",
			},
		}, "internal/sourcecatalog/open.go:probe", false},
		{argumentCase{
			"process-launches-use-the-typed-door", file,
			"package app\nimport raw \"os/exec\"\nfunc probe() { raw.$(\"test\") }\n",
			"Command", "LookPath", 3, map[string]string{"lycaon/internal/exec/api.go": execStub},
		}, file + ":probe:native", false},
		{argumentCase{
			"engine-launch-doors-route-through-the-broker", pipe,
			"package exec\nfunc relayThroughBroker() {}\nfunc pipeline() { $ }\n",
			"_ = relayThroughBroker", "relayThroughBroker()", 1, map[string]string{
				"lycaon/internal/exec/supervisor_linux.go": "package exec\nfunc supervisor() { relayThroughBroker() }",
			},
		}, pipe, false},
		{argumentCase{
			"raw-process-signals-stay-in-platform-adapters", "cmd/tool/main.go",
			"package main\nimport process \"os\"\nfunc probe() { _ = process.$ }\nfunc main() {}\n",
			"FindProcess", "Getpid", 3, map[string]string{
				"lycaon/internal/osprocess/adapter.go": "package osprocess\n",
				"lycaon/.golangci.yml": `linters:
  enable: [forbidigo]
  settings:
    forbidigo:
      forbid:
        - pattern: ^syscall\.Kill$
        - pattern: ^(golang\.org/x/sys/)?unix\.(Kill|Killpg|PidfdSendSignal)$
        - pattern: ^os\.FindProcess$
`,
			},
		}, "cmd/tool/main.go:probe", false},
		{argumentCase{
			"portable-python-runtime-construction-verifies-the-image", "internal/portablepython/service.go",
			`package portablepython
import rt "github.com/lycaon/lycaon/internal/pythonruntime"
func NewService() rt.Runtime { return rt.NewVerifiedRuntime() }
func probe() { _ = rt.$ }
`, "AlternateBackend", "NewVerifiedRuntime", 4, map[string]string{"lycaon/" + proof: runtimeConstructionFixture},
		}, "github.com/lycaon/lycaon/internal/pythonruntime.AlternateBackend", false},
		{argumentCase{
			"portable-python-verification-result-is-construction-local", proof,
			runtimeConstructionFixture + "func $Keep(proof *verifiedImage) {}\n",
			"", "private", 10, nil,
		}, proof + ":Keep", true},
		{argumentCase{
			"portable-python-guest-http-uses-mediated-bridge", bridge,
			`package pythonhttp
import "net/http"
type GuestHTTPAdapter struct{}
func (*GuestHTTPAdapter) HandleJSON(any, []byte) ([]byte, error) { http.$("url"); return nil, nil }
func (*GuestHTTPAdapter) ReadStreamChunk(any, string, int) ([]byte, error) { return nil, nil }
`, "Get", "CanonicalHeaderKey", 4, portablePythonHTTPBase,
		}, bridge + ":(*GuestHTTPAdapter).HandleJSON", false},
		{argumentCase{
			"portable-python-workspace-mounts-use-mediated-fs", "internal/pythonruntime/probe.go",
			"package pythonruntime\nfunc probe() { _ = $ }\n",
			"&hostDirSysFS{}", "NewWorkspaceSysFS()", 2, wazeroStub,
		}, "internal/pythonruntime/probe.go:probe", true},
	} {
		t.Run(row.tc.rule, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Rule(t, forbiddencalls.Family, row.tc.rule)
			if !row.owner {
				rule = invariantstest.Bare(rule)
			}
			row.tc.checkRule(t, rule, row.key)
		})
	}
}
