// pw-vault-identity holds each user's credential vault identity for the
// installed Painted Wolf Code engine. systemd starts it on demand from its
// socket unit as a dynamic user, so the identities at rest belong to no
// login user, and it releases one only to a verified engine whose parent is
// the installed desktop app.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/launchverify"
	"github.com/lycaon/lycaon/internal/osprocess"
)

const (
	// systemd passes activated sockets from this descriptor on.
	listenFDsStart = 3
	idleExit       = 2 * time.Minute
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "pw-vault-identity: %v\n", err)
		os.Exit(1)
	}
}

var errNegativeIdleExit = errors.New("idle-exit must not be negative")

type runConfig struct {
	socket      string
	state       string
	generations string
	policy      string
	trustPolicy string
	locks       string
	procRoot    string
	idle        time.Duration
	dedicated   bool
}

func parseRunConfig(args []string) (runConfig, error) {
	fs := flag.NewFlagSet("pw-vault-identity", flag.ContinueOnError)
	socket := fs.String("socket", "", "listen on this socket path instead of the systemd-activated descriptor")
	state := fs.String("state", os.Getenv("STATE_DIRECTORY"), "directory holding per-user identities")
	generations := fs.String("generations", launchverify.DefaultGenerationsDir, "installed payload generations directory")
	policy := fs.String("policy", launchverify.DefaultPolicyPath, "installed launch policy path")
	trustPolicy := fs.String("trust-policy", "", "root-controlled policy selecting exact package generations and executable closures")
	locks := fs.String("locks", launchverify.DefaultLocksDir, "generation lifetime locks directory")
	procRoot := fs.String("proc", "/proc", "process filesystem root")
	idle := fs.Duration("idle-exit", idleExit, "idle shutdown duration; zero serves until stopped")
	dedicated := fs.Bool("require-dedicated-protection", false, "require a dedicated non-root service uid and only CAP_SYS_PTRACE before listening")
	if err := fs.Parse(args); err != nil {
		return runConfig{}, err
	}
	if *state == "" {
		return runConfig{}, errors.New("a state directory is required (STATE_DIRECTORY or --state)")
	}
	if *idle < 0 {
		return runConfig{}, errNegativeIdleExit
	}
	return runConfig{
		socket:      *socket,
		state:       *state,
		generations: *generations,
		policy:      *policy,
		trustPolicy: *trustPolicy,
		locks:       *locks,
		procRoot:    *procRoot,
		idle:        *idle,
		dedicated:   *dedicated,
	}, nil
}

func run(args []string) error {
	cfg, err := parseRunConfig(args)
	if err != nil {
		return err
	}
	if cfg.dedicated {
		if err := requireDedicatedProtection(); err != nil {
			return err
		}
	}
	if err := osprocess.DisableDumps(); err != nil {
		return fmt.Errorf("disable dumps: %w", err)
	}
	listener, err := listen(context.Background(), cfg.socket)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	server := &Server{
		Store: &Store{Root: cfg.state},
		Verifier: launchverify.Verifier{
			ProcRoot:       cfg.procRoot,
			GenerationsDir: cfg.generations,
			PolicyPath:     cfg.policy,
			LocksDir:       cfg.locks,
		},
		TrustPolicy: cfg.trustPolicy,
		PeerOf:      peerCredentials,
		IdleExit:    cfg.idle,
		Log:         slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}
	return server.Serve(ctx, listener)
}

// listen takes the socket systemd activated, or binds path for a manual run.
func listen(ctx context.Context, path string) (net.Listener, error) {
	if path != "" {
		_ = os.Remove(path)
		var config net.ListenConfig
		listener, err := config.Listen(ctx, "unix", path)
		if err != nil {
			return nil, err
		}
		// Any user may connect; the service decides from peer credentials.
		if err := os.Chmod(path, 0o666); err != nil { // #nosec G302 -- the socket is the public door by design.
			_ = listener.Close()
			return nil, err
		}
		return listener, nil
	}
	if pid, err := strconv.Atoi(os.Getenv("LISTEN_PID")); err != nil || pid != os.Getpid() {
		return nil, errors.New("no activated socket: LISTEN_PID does not name this process")
	}
	if count, err := strconv.Atoi(os.Getenv("LISTEN_FDS")); err != nil || count != 1 {
		return nil, errors.New("exactly one activated socket is expected")
	}
	file := os.NewFile(uintptr(listenFDsStart), "vault-identity.sock")
	if file == nil {
		return nil, errors.New("the activated socket descriptor is not open")
	}
	defer func() { _ = file.Close() }()
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, fmt.Errorf("adopt activated socket: %w", err)
	}
	return listener, nil
}
