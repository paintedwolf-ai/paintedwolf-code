package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/app"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/descriptors"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitcredential"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/installbinding"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/nativeproxy"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/scan/scanworker"
	"github.com/lycaon/lycaon/internal/shellcontract"
	"github.com/lycaon/lycaon/internal/startupprotocol"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ssh-proxy-command" {
		os.Exit(runSSHProxyCommand(os.Args[2:]))
	}
	// On Linux, let the supervisor inspect the helper's connect and let the
	// broker verify its identity before the helper makes itself non-dumpable.
	// The helper handles credential bytes only after protecting its memory.
	if runtime.GOOS == "linux" && len(os.Args) > 1 && os.Args[1] == "git-credential-vault" && !configdir.IsDevelopmentBuild() {
		os.Exit(runGitCredentialVault(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == execpkg.ReaperCommand {
		os.Exit(execpkg.RunReaper(os.Stdin))
	}
	// The log viewer takes this process's place and may open a descriptor the
	// shell handed over, as in pw logs --file <(zcat FILE).
	if len(os.Args) > 1 && os.Args[1] == "logs" {
		os.Exit(reportCLIResult(os.Stderr, runLogs(os.Args[2:])))
	}
	// The modes above and in package initialization are handed descriptors on purpose.
	descriptors.RetainInherited(lineage.InheritedMarker()...)
	confine.EnableAutoConfine()

	os.Exit(runCLI(os.Args[1:]))
}

func runGitCredentialVault(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "pw: usage: pw git-credential-vault {get|store|erase}")
		return 1
	}
	if err := gitcredential.ForwardProtected(args[0], os.Getenv(gitcredential.SocketEnv), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "pw: %v\n", err)
		return 1
	}
	return 0
}

// runCLI manages the signal-aware process context.
func runCLI(args []string) int {
	if !configdir.IsDevelopmentBuild() {
		if err := osprocess.DisableDumps(); err != nil {
			fmt.Fprintf(os.Stderr, "pw: protect process memory: %v\n", err)
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return reportCLIResult(os.Stderr, run(ctx, args))
}

func reportCLIResult(stderr io.Writer, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintf(stderr, "pw: %v\n", err)
	if errors.Is(err, hostlock.ErrStoreInstanceLocked) {
		return shellcontract.Values.StoreInstanceLockedExit
	}
	return 1
}

func run(ctx context.Context, args []string) error {
	retention, err := configlayout.RetainRunningNix(ctx)
	if err != nil {
		return err
	}
	defer retention.Close()
	if len(args) == 1 && args[0] == "internal-nix-retain" {
		return runNixRetainer(ctx, retention.LockPath, os.Stdin, os.Stdout)
	}
	kind, verb, rest := classifyArgs(args)
	switch kind {
	case dispatchOpen:
		return runOpen(ctx, rest)
	case dispatchVersion:
		return printVersion(os.Stdout, rest)
	case dispatchVerb:
	}
	switch verb {
	case "serve":
		dbPath, err := parseServeDBFlag(rest)
		if err != nil {
			return err
		}
		return runServe(ctx, dbPath)
	case "open":
		return runOpen(ctx, rest)
	case "ls":
		return runLs(ctx, rest)
	case "completion":
		return runCompletion(rest)
	case "diagnostics":
		return runDiagnostics(ctx, rest)
	case "credentials":
		return runCredentials(ctx, rest)
	case "token":
		return runToken(rest, os.Stdout)
	case "placements":
		return runPlacements(ctx, rest, os.Stdout)
	case "git-credential-osxkeychain":
		if len(rest) != 1 {
			return errors.New("usage: pw git-credential-osxkeychain {get|store|erase}")
		}
		return gitcredential.Run(rest[0], os.Stdin, os.Stdout)
	case "git-credential-vault":
		if len(rest) != 1 {
			return errors.New("usage: pw git-credential-vault {get|store|erase}")
		}
		return gitcredential.Forward(rest[0], os.Getenv(gitcredential.SocketEnv), os.Stdin, os.Stdout)
	case "scan":
		if len(rest) < 1 || rest[0] != "engines" {
			return fmt.Errorf("usage: pw scan engines {list|check|validate} [--project DIR]")
		}
		return runScanEngines(ctx, rest[1:])
	case "internal-system-proxy":
		if len(rest) != 0 {
			return errors.New("native proxy helper accepts its request on stdin")
		}
		return nativeproxy.Serve(os.Stdin, os.Stdout)
	case "internal-scan-worker":
		return scanworker.Serve(ctx, os.Stdin, os.Stdout)
	case "workflow":
		installAuthorCatalog(ctx)
		return runWorkflow(ctx, rest)
	case "extensions":
		return runExtensions(ctx, rest)
	case "rules":
		installAuthorCatalog(ctx)
		return runRules(ctx, rest)
	case "prompts":
		installAuthorCatalog(ctx)
		return runPrompts(ctx, rest)
	case "browser":
		return runBrowser(ctx, rest)
	case "local-model":
		return runLocalModel(ctx, rest, os.Stdout, request)
	case "decide":
		return runDecide(ctx, rest)
	default:
		return fmt.Errorf("unknown command %q", verb)
	}
}

func parseServeDBFlag(args []string) (string, error) {
	dbPath := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--db":
			if i+1 >= len(args) {
				return "", fmt.Errorf("--db requires a path argument")
			}
			dbPath = args[i+1]
			i++
		default:
			return "", fmt.Errorf("unknown argument %q", args[i])
		}
	}
	return dbPath, nil
}

// defaultServeMemoryLimit bounds the Go runtime heap/metadata soft limit for
// `pw serve` so total process RSS (including binary text, cgo/SQLite, and
// goroutine stacks across long soaks) stays comfortably below the 512 MiB
// sidecar ceiling when callers have not explicitly configured GOMEMLIMIT.
const defaultServeMemoryLimit int64 = 256 << 20

func applyDefaultServeMemoryLimit() (int64, bool) {
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != "" {
		return 0, false
	}
	return debug.SetMemoryLimit(defaultServeMemoryLimit), true
}

// runServe stops on a signal from any phase: during the build it cancels
// in-flight children and stops between steps; once serving, Run drains.
func runServe(signals context.Context, dbPath string) error {
	applyDefaultServeMemoryLimit()
	defer observability.FlushConsole() //nolint:contextcheck // flushing must outlive the serve context
	if err := httpclient.PinSystemTrust(); err != nil {
		return fmt.Errorf("load system trust: %w", err)
	}
	// Shipped helpers must come from the installation this engine started from.
	binding, err := installbinding.CaptureRunning()
	if err != nil {
		return fmt.Errorf("bind the running installation: %w", err)
	}
	installbinding.Install(binding)
	ctx, cancel := context.WithCancel(signals)
	defer cancel()
	startReaper() //nolint:contextcheck // the reaper outlives the serve context
	cfg := configuration.Config{}
	startup, err := startupprotocol.FromEnvironment(os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	if startup != nil {
		defer startup.Close()
		cfg.Startup = startup
	}
	cfg.DBPath = dbPath
	if err := readStartupAPIToken(os.Stdin, &cfg); err != nil {
		return err
	}
	// A desktop that is gone reads neither output nor logs. Writing to it must
	// fail, not end the engine while a Git change runs.
	brokenPipes := make(chan os.Signal, 1)
	signal.Notify(brokenPipes, syscall.SIGPIPE)
	defer signal.Stop(brokenPipes)
	if strings.TrimSpace(os.Getenv(startupprotocol.ControlStdinEnv)) != "" {
		go func() {
			_ = startupprotocol.ReadControlShutdown(os.Stdin)
			cancel()
		}()
	}
	if root := strings.TrimSpace(os.Getenv("LYCAON_CONFIG_ROOT")); root != "" {
		cfg.ConfigRoot = root
	}
	serveApp, err := app.Build(ctx, cfg)
	if ctx.Err() != nil {
		// Shutdown was requested during startup, which is not a startup failure.
		if serveApp != nil {
			_ = serveApp.Close() //nolint:contextcheck // shutdown runs after the serve context ends
		}
		return nil
	}
	if err != nil {
		if startup != nil {
			_ = startup.Failed(startupFailureCode(err))
		}
		return err
	}
	defer func() { _ = serveApp.Close() }() //nolint:contextcheck // shutdown runs after the serve context ends
	return serveApp.Run(ctx)
}

func readStartupAPIToken(r io.Reader, cfg *configuration.Config) error {
	if strings.TrimSpace(os.Getenv(startupprotocol.APITokenStdinEnv)) == "" {
		return nil
	}
	token, err := startupprotocol.ReadAPITokenFrame(r)
	if err != nil {
		return err
	}
	cfg.APIToken = token
	return nil
}

// startReaper keeps the engine's children from outliving it; without the
// companion they still end with orderly shutdown, so failure only warns.
func startReaper() {
	self, err := os.Executable()
	if err == nil {
		err = execpkg.StartReaper(self, execpkg.ReaperCommand)
	}
	if err != nil {
		slog.Warn("process reaper unavailable; engine children can outlive an abrupt exit", "err", err)
	}
}
