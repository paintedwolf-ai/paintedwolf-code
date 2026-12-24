package fzfhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const (
	defaultMaxOptionFileBytes   int64 = 256 << 10
	defaultMaxHistoryBytes      int64 = 1 << 20
	defaultMaxWalkerEntries           = 100_000
	defaultMaxWalkerOutputBytes int64 = 16 << 20
	defaultMaxChildOutputBytes  int64 = 4 << 20
	// MaxChildReceipts bounds per-session retained child receipts when no external sink owns them.
	MaxChildReceipts = 32
)

// ChildReceipt records structured provenance for one child command invocation
// or refusal executed on behalf of a native fzf session. Raw expanded commands
// and arbitrary error prose are intentionally omitted to prevent secret leakage.
type ChildReceipt struct {
	Kind        string
	ExitCode    int
	StdoutBytes int
	StderrBytes int
	Duration    time.Duration
	Refused     bool
	RefusalCode string
	Reason      string
}

// HostAuthorityConfig wires a native fzf session or portable effect port to
// the existing host permission, held-path, and confined child execution owners.
// No capability is enabled via default booleans. Tool names the invoking tool
// in write-scope rejections; without WriteHistory, history writes refuse.
type HostAuthorityConfig struct {
	ToolContext          tools.ToolContext
	Paths                *projectpaths.ProgramPaths
	Launch               lycexec.LaunchPlan
	AllowedRoot          string
	MaxOptionFileBytes   int64
	MaxHistoryBytes      int64
	MaxWalkerEntries     int
	MaxWalkerOutputBytes int64
	MaxChildOutputBytes  int64
	AllowExec            func(ctx context.Context, kind, command string) error
	ListenGrant          ListenGrant
	AllowClipboard       bool
	ClipboardSink        func(ctx context.Context, text string) error
	AllowPopup           bool
	OnChildReceipt       func(ChildReceipt)
	Tool                 string
	WriteHistory         HistoryWriter
	ExecRunner           func(ctx context.Context, cwd, command string, env map[string]string) ([]byte, int, error)
}

// ListenGrant reads the owner of the local-listen grant. Watch calls back
// whenever that grant can have ended, before the change that ends it returns.
// The zero value stands for the grant fixed in the tool context.
type ListenGrant struct {
	Current func(ctx context.Context) confine.LocalNetworkGrant
	Watch   func(ended func()) (stop func())
}

// HostAuthority enforces live host permissions, root attachment, held-path
// reads/writes, confined child execution with receipts, and mid-session
// revocation cancellation for both terminal_open and portable command fzf.
type HostAuthority struct {
	cfg               HostAuthorityConfig
	mu                sync.Mutex
	sessionCancel     context.CancelFunc
	listeners         []*hostListener
	receipts          []ChildReceipt
	receiptsTotal     int
	receiptsTruncated bool
}

// NewHostAuthority constructs a host-backed effect authorizer and held-path/exec owner.
func NewHostAuthority(cfg HostAuthorityConfig) *HostAuthority {
	if cfg.MaxOptionFileBytes <= 0 {
		cfg.MaxOptionFileBytes = defaultMaxOptionFileBytes
	}
	if cfg.MaxHistoryBytes <= 0 {
		cfg.MaxHistoryBytes = defaultMaxHistoryBytes
	}
	if cfg.MaxWalkerEntries <= 0 {
		cfg.MaxWalkerEntries = defaultMaxWalkerEntries
	}
	if cfg.MaxWalkerOutputBytes <= 0 {
		cfg.MaxWalkerOutputBytes = defaultMaxWalkerOutputBytes
	}
	if cfg.MaxChildOutputBytes <= 0 {
		cfg.MaxChildOutputBytes = defaultMaxChildOutputBytes
	}
	return &HostAuthority{cfg: cfg}
}

// AttachCancel registers the session context cancel function so any live
// authority failure immediately cancels ongoing work, children, and listeners.
func (h *HostAuthority) AttachCancel(cancel context.CancelFunc) {
	h.mu.Lock()
	h.sessionCancel = cancel
	h.mu.Unlock()
}

// trackListener registers an active listener to be closed on revocation or session close.
func (h *HostAuthority) trackListener(l *hostListener) {
	h.mu.Lock()
	h.listeners = append(h.listeners, l)
	h.mu.Unlock()
}

// ReleaseListeners closes all tracked listeners.
func (h *HostAuthority) ReleaseListeners() {
	h.mu.Lock()
	ls := h.listeners
	h.listeners = nil
	h.mu.Unlock()
	for _, l := range ls {
		_ = l.Close()
	}
}

// ChildReceipts returns a snapshot of locally retained child receipts (bounded
// to MaxChildReceipts). When OnChildReceipt is configured, the external owner
// holds the bounded receipt stream to avoid duplicate accumulation.
func (h *HostAuthority) ChildReceipts() []ChildReceipt {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ChildReceipt, len(h.receipts))
	copy(out, h.receipts)
	return out
}

// ChildReceiptStats returns retained receipts, total count, and truncation flag.
func (h *HostAuthority) ChildReceiptStats() ([]ChildReceipt, int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ChildReceipt, len(h.receipts))
	copy(out, h.receipts)
	return out, h.receiptsTotal, h.receiptsTruncated
}

func (h *HostAuthority) recordReceipt(r ChildReceipt) {
	h.mu.Lock()
	cb := h.cfg.OnChildReceipt
	if cb == nil {
		h.receiptsTotal++
		if len(h.receipts) >= MaxChildReceipts {
			copy(h.receipts, h.receipts[1:])
			h.receipts[len(h.receipts)-1] = r
			h.receiptsTruncated = true
		} else {
			h.receipts = append(h.receipts, r)
		}
	}
	h.mu.Unlock()
	if cb != nil {
		cb(r)
	}
}

func structuredReceiptOutcome(err error) (code string, reason string) {
	if err == nil {
		return "", ""
	}
	var ref *RefusalError
	if errors.As(err, &ref) {
		return ref.Code.String(), ref.Reason
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "CONTEXT_CANCELED", "context_canceled"
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Code.String(), "host_refused"
	}
	return "EXEC_FAILED", "command_failed"
}

func (h *HostAuthority) triggerRevocation() {
	h.mu.Lock()
	cancel := h.sessionCancel
	ls := h.listeners
	h.listeners = nil
	h.mu.Unlock()
	for _, l := range ls {
		l.withdraw()
	}
	if cancel != nil {
		cancel()
	}
}

// CheckCurrentAuthority rechecks live root attachment and the launch action lease.
// On failure, it cancels ongoing work and closes active listeners immediately.
func (h *HostAuthority) CheckCurrentAuthority(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if reject := tools.ValidateRootsCurrent(h.cfg.ToolContext); reject != nil {
		h.triggerRevocation()
		return &RefusalError{
			Code:   policycode.FzfAuthorityRevoked,
			Effect: "session",
			Reason: "root_detached",
			Detail: reject.Error(),
		}
	}
	if h.cfg.Launch.CurrentAuthority != nil {
		if err := h.cfg.Launch.CurrentAuthority(ctx); err != nil {
			h.triggerRevocation()
			return &RefusalError{
				Code:   policycode.FzfAuthorityRevoked,
				Effect: "session",
				Reason: "authority_revoked",
				Detail: err.Error(),
			}
		}
	}
	return nil
}

// ReadOptionFile reads FZF_DEFAULT_OPTS_FILE through the held-path owner and
// returns its bytes and SHA-256 hex revision digest.
func (h *HostAuthority) ReadOptionFile(ctx context.Context, optPath string) ([]byte, string, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return nil, "", err
	}
	if h.cfg.Paths == nil {
		return nil, "", &RefusalError{
			Code:   policycode.FzfOptsFileRefused,
			Effect: "option-file",
			Reason: "no_path_owner",
		}
	}
	bound, err := h.cfg.Paths.Bind(ctx, optPath, false)
	if err != nil {
		return nil, "", &RefusalError{
			Code:   policycode.FzfOptsFileRefused,
			Effect: "option-file",
			Reason: "path_refused",
			Detail: err.Error(),
		}
	}
	data, err := readBoundFileLimited(bound, h.cfg.MaxOptionFileBytes)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

// AuthorizeCommand rechecks live host authority and execution permissions.
func (h *HostAuthority) AuthorizeCommand(ctx context.Context, kind string, command string) error {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		code, reason := structuredReceiptOutcome(err)
		h.recordReceipt(ChildReceipt{Kind: kind, Refused: true, RefusalCode: code, Reason: reason})
		return err
	}
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return &RefusalError{Code: policycode.FzfEffectRefused, Effect: kind, Reason: "empty_command"}
	}
	if h.cfg.AllowExec != nil {
		if err := h.cfg.AllowExec(ctx, kind, trimmed); err != nil {
			code, reason := structuredReceiptOutcome(err)
			h.recordReceipt(ChildReceipt{Kind: kind, Refused: true, RefusalCode: code, Reason: reason})
			return err
		}
		return nil
	}
	// Never infer execution authority merely from Launch.Kind != ""; require a
	// real confinement owner AND non-read-only execution posture.
	if h.cfg.Launch.Confinement == nil && h.cfg.ExecRunner == nil {
		h.recordReceipt(ChildReceipt{Kind: kind, Refused: true, RefusalCode: "FZF_EXEC_REFUSED", Reason: "confinement_missing"})
		return &RefusalError{
			Code:   policycode.FzfExecRefused,
			Effect: kind,
			Reason: "exec_not_granted",
			Detail: "confined execution owner required for fzf command callbacks",
		}
	}
	if h.cfg.ToolContext.Source.ReadOnly {
		h.recordReceipt(ChildReceipt{Kind: kind, Refused: true, RefusalCode: "FZF_EXEC_REFUSED", Reason: "read_only_session"})
		return &RefusalError{
			Code:   policycode.FzfExecRefused,
			Effect: kind,
			Reason: "read_only_session",
			Detail: "command execution callbacks are refused in read-only sessions",
		}
	}
	return nil
}

// ExecCommand runs an admitted child command through lycexec.Run under the
// bound LaunchPlan, enforcing output budgets and recording a ChildReceipt.
func (h *HostAuthority) ExecCommand(ctx context.Context, kind string, command string, env map[string]string) ([]byte, []byte, int, error) {
	if err := h.AuthorizeCommand(ctx, kind, command); err != nil {
		return nil, nil, 2, err
	}
	start := time.Now()
	cwd := h.cfg.AllowedRoot
	if h.cfg.Paths != nil {
		cwd = h.cfg.Paths.Cwd().Abs
	}
	var (
		out  []byte
		code int
		err  error
	)
	if h.cfg.ExecRunner != nil {
		out, code, err = h.cfg.ExecRunner(ctx, cwd, command, env)
	} else {
		out, code, err = lycexec.Run(ctx, "sh", []string{"-c", command}, lycexec.ExecOpts{
			Dir:       cwd,
			InlineEnv: env,
			Launch:    h.cfg.Launch,
		})
	}
	if int64(len(out)) > h.cfg.MaxChildOutputBytes {
		out = out[:h.cfg.MaxChildOutputBytes]
	}
	rec := ChildReceipt{
		Kind:        kind,
		ExitCode:    code,
		StdoutBytes: len(out),
		Duration:    time.Since(start),
	}
	if err != nil {
		rec.RefusalCode, rec.Reason = structuredReceiptOutcome(err)
	}
	h.recordReceipt(rec)
	return out, nil, code, err
}

// AuthorizeListen checks live local-network grants and root attachment.
func (h *HostAuthority) AuthorizeListen(ctx context.Context, addr fzf.HostListenAddr, unsafe bool) error {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	var grant confine.LocalNetworkGrant
	if h.cfg.ListenGrant.Current != nil {
		grant = h.cfg.ListenGrant.Current(ctx)
	} else {
		grant = tools.LocalNetworkGrantOf(h.cfg.ToolContext)
	}
	if !grant.Listen {
		return &RefusalError{Code: policycode.FzfListenRefused, Effect: "listen", Reason: "listen_not_granted"}
	}
	if !addr.IsLocal() {
		return &RefusalError{Code: policycode.FzfListenRefused, Effect: "listen", Reason: "remote_listen_not_granted"}
	}
	if addr.Sock == "" && len(grant.ListenPorts) > 0 {
		if addr.Port == 0 {
			return &RefusalError{
				Code:   policycode.FzfListenRefused,
				Effect: "listen",
				Reason: "ephemeral_port_not_granted",
				Detail: "dynamic port 0 is refused when listener grant is restricted to specific ports",
			}
		}
		allowedPort := false
		for _, p := range grant.ListenPorts {
			if int(p) == addr.Port {
				allowedPort = true
				break
			}
		}
		if !allowedPort {
			return &RefusalError{Code: policycode.FzfListenRefused, Effect: "listen", Reason: "listen_port_not_granted"}
		}
	}
	if addr.Sock != "" {
		if h.cfg.Paths == nil {
			return &RefusalError{Code: policycode.FzfListenRefused, Effect: "listen", Reason: "no_path_owner"}
		}
		if _, err := h.cfg.Paths.Bind(ctx, addr.Sock, true); err != nil {
			return &RefusalError{Code: policycode.FzfListenRefused, Effect: "listen", Reason: "socket_outside_root", Detail: err.Error()}
		}
	}
	if unsafe {
		return &RefusalError{Code: policycode.FzfListenRefused, Effect: "listen-unsafe", Reason: "listen_unsafe_not_granted"}
	}
	return nil
}

// WatchListenAuthority calls fn whenever a fact behind CheckListenAuthority can
// have ended: the listen grant, an attached root, or the worker branch.
func (h *HostAuthority) WatchListenAuthority(fn func()) (stop func()) {
	stopGrant := func() {}
	if h.cfg.ListenGrant.Watch != nil {
		stopGrant = h.cfg.ListenGrant.Watch(fn)
	}
	stopRoots := h.cfg.ToolContext.Source.RootHistory.Watch(fn)
	stopBranch := func() {}
	if branch := h.cfg.ToolContext.Source.BranchWorkspace; branch != nil {
		stopBranch = branch.Watch(fn)
	}
	return func() {
		stopGrant()
		stopRoots()
		stopBranch()
	}
}

// CheckListenAuthority revalidates live listener authority (including port
// restrictions and root/lease authority). On failure, it triggers immediate
// revocation so idle listeners shut down and active children are terminated.
func (h *HostAuthority) CheckListenAuthority(ctx context.Context, boundAddr fzf.HostListenAddr, unsafe bool) error {
	if err := h.AuthorizeListen(ctx, boundAddr, unsafe); err != nil {
		h.triggerRevocation()
		return err
	}
	return nil
}

// AuthorizeClipboard requires both explicit clipboard grant and an actual sink.
func (h *HostAuthority) AuthorizeClipboard(ctx context.Context) error {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	if !h.cfg.AllowClipboard {
		return &RefusalError{Code: policycode.FzfClipboardRefused, Effect: "clipboard", Reason: "clipboard_not_granted"}
	}
	if h.cfg.ClipboardSink == nil {
		return &RefusalError{Code: policycode.FzfClipboardRefused, Effect: "clipboard", Reason: "no_clipboard_sink"}
	}
	return nil
}

// AuthorizePopup requires explicit popup grant and live authority.
func (h *HostAuthority) AuthorizePopup(ctx context.Context, _ string) error {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	if !h.cfg.AllowPopup {
		return &RefusalError{Code: policycode.FzfPopupRefused, Effect: "popup", Reason: "popup_not_granted"}
	}
	return nil
}

func readBoundFileLimited(bound projectpaths.BoundPath, maxBytes int64) ([]byte, error) {
	shared, err := bound.OpenSharedRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = shared.Close() }()
	f, err := bound.OpenWithRoot(shared)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, &RefusalError{
			Code:   policycode.FzfFileBudgetExceeded,
			Effect: "file",
			Reason: "file_budget_exceeded",
		}
	}
	return data, nil
}
