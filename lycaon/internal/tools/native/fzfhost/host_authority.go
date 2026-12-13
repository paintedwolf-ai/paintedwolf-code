package fzfhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/protectedpath"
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
// No capability is enabled via default booleans.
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
	LiveListenGrant      func(ctx context.Context) confine.LocalNetworkGrant
	AllowClipboard       bool
	ClipboardSink        func(ctx context.Context, text string) error
	AllowPopup           bool
	OnChildReceipt       func(ChildReceipt)
	BeforeHistoryCreate  func()
	ExecRunner           func(ctx context.Context, cwd, command string, env map[string]string) ([]byte, int, error)
}

// HostAuthority enforces live host permissions, root attachment, held-path
// reads/writes, confined child execution with receipts, and mid-session
// revocation cancellation for both terminal_open and portable command fzf.
type HostAuthority struct {
	cfg               HostAuthorityConfig
	mu                sync.Mutex
	sessionCancel     context.CancelFunc
	listeners         []io.Closer
	receipts          []ChildReceipt
	receiptsTotal     int
	receiptsTruncated bool
}

// NewHostAuthority constructs a host-backed EffectAuthorizer and held-path/exec owner.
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

// TrackListener registers an active listener to be closed on revocation or session close.
func (h *HostAuthority) TrackListener(c io.Closer) {
	if c == nil {
		return
	}
	h.mu.Lock()
	h.listeners = append(h.listeners, c)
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
		return ref.Code, ref.Reason
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "CONTEXT_CANCELED", "context_canceled"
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
		_ = l.Close()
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
			Code:   "FZF_AUTHORITY_REVOKED",
			Effect: "session",
			Reason: "root_detached",
			Detail: reject.Error(),
		}
	}
	if h.cfg.Launch.CurrentAuthority != nil {
		if err := h.cfg.Launch.CurrentAuthority(ctx); err != nil {
			h.triggerRevocation()
			return &RefusalError{
				Code:   "FZF_AUTHORITY_REVOKED",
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
			Code:   "FZF_OPTS_FILE_REFUSED",
			Effect: "option-file",
			Reason: "no_path_owner",
		}
	}
	bound, err := h.cfg.Paths.Bind(ctx, optPath, false)
	if err != nil {
		return nil, "", &RefusalError{
			Code:   "FZF_OPTS_FILE_REFUSED",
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
		return &RefusalError{Code: "FZF_EFFECT_REFUSED", Effect: kind, Reason: "empty_command"}
	}
	if isClipboardHelperCommand(trimmed) && (!h.cfg.AllowClipboard || h.cfg.ClipboardSink == nil) {
		h.recordReceipt(ChildReceipt{Kind: kind, Refused: true, RefusalCode: "FZF_CLIPBOARD_REFUSED", Reason: "clipboard_not_granted"})
		return &RefusalError{
			Code:   "FZF_CLIPBOARD_REFUSED",
			Effect: "clipboard",
			Reason: "clipboard_not_granted",
			Detail: "clipboard helper requires explicit clipboard grant and sink",
		}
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
			Code:   "FZF_EXEC_REFUSED",
			Effect: kind,
			Reason: "exec_not_granted",
			Detail: "confined execution owner required for fzf command callbacks",
		}
	}
	if h.cfg.ToolContext.Source.ReadOnly {
		h.recordReceipt(ChildReceipt{Kind: kind, Refused: true, RefusalCode: "FZF_EXEC_REFUSED", Reason: "read_only_session"})
		return &RefusalError{
			Code:   "FZF_EXEC_REFUSED",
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

// AuthorizeHistory validates read or write history access through the held-path
// owner, preserving ordinary read/write separation (read-only sessions may read
// admitted history files if readable, but history writes require write authority).
func (h *HostAuthority) AuthorizeHistory(ctx context.Context, path string, write bool) (string, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return "", err
	}
	if h.cfg.Paths == nil {
		return "", &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "no_path_owner"}
	}
	if write && h.cfg.ToolContext.Source.ReadOnly {
		return "", &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "history_write_read_only",
			Detail: "history write refused in read-only session",
		}
	}
	bound, err := h.cfg.Paths.Bind(ctx, path, write)
	if err != nil {
		reason := "history_read_refused"
		if write {
			reason = "history_write_refused"
		}
		return "", &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: reason,
			Detail: err.Error(),
		}
	}
	if protectedpath.IsCredentialFile(bound.Resolved.ScopeRel) {
		return "", &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "credential_path_refused",
		}
	}
	return bound.Resolved.Abs, nil
}

// ReadHistoryLines reads a history file through the held-path owner up to MaxHistoryBytes.
func (h *HostAuthority) ReadHistoryLines(ctx context.Context, path string) ([]string, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return nil, err
	}
	if h.cfg.Paths == nil {
		return nil, &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "no_path_owner"}
	}
	bound, err := h.cfg.Paths.Bind(ctx, path, false)
	if err != nil {
		return nil, &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "history_read_refused",
			Detail: err.Error(),
		}
	}
	if protectedpath.IsCredentialFile(bound.Resolved.ScopeRel) {
		return nil, &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "credential_path_refused"}
	}
	data, err := readBoundFileLimited(bound, h.cfg.MaxHistoryBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	trimmed := strings.Trim(string(data), "\n")
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\n"), nil
}

// EnsureHistoryFile implements fzf filter-mode --history setup through the
// held-path owner: authorizes both read and write access, fails closed on
// denied/unknown reads, leaves an existing history file unchanged, and creates
// an empty file exclusively via fseffect.CreateApprovedFile (O_CREAT|O_EXCL|O_NOFOLLOW)
// after revalidating live authority so a concurrent occupant is never replaced.
func (h *HostAuthority) EnsureHistoryFile(ctx context.Context, path string) (created bool, err error) {
	if _, err := h.AuthorizeHistory(ctx, path, false); err != nil {
		return false, err
	}
	if _, err := h.AuthorizeHistory(ctx, path, true); err != nil {
		return false, err
	}
	boundRead, rErr := h.cfg.Paths.Bind(ctx, path, false)
	if rErr != nil {
		return false, &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "history_read_refused", Detail: rErr.Error()}
	}
	if _, readErr := readBoundFileLimited(boundRead, h.cfg.MaxHistoryBytes); readErr == nil {
		return false, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return false, readErr
	}
	boundWrite, err := h.cfg.Paths.Bind(ctx, path, true)
	if err != nil {
		return false, &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "history_write_refused", Detail: err.Error()}
	}
	parentID, err := reviewedParentIdentity(filepath.Dir(boundWrite.Resolved.Abs))
	if err != nil {
		return false, err
	}
	if h.cfg.BeforeHistoryCreate != nil {
		h.cfg.BeforeHistoryCreate()
	}
	// Revalidate live authority immediately before exclusive creation.
	if authErr := h.CheckCurrentAuthority(ctx); authErr != nil {
		return false, authErr
	}
	loc := fseffect.Location{Root: boundWrite.Resolved.Root.Path, Rel: boundWrite.Resolved.ScopeRel}
	_, _, err = fseffect.CreateApprovedFile(loc, parentID, 0o600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func reviewedParentIdentity(dir string) (string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return fspath.FileIdentity(f)
}

// AppendHistoryLine appends entry to path using held-path write authority and
// fseffect.Replace, enforcing MaxHistoryBytes and read/write separation.
func (h *HostAuthority) AppendHistoryLine(ctx context.Context, path string, entry string, maxSize int) error {
	if entry == "" {
		return nil
	}
	if _, err := h.AuthorizeHistory(ctx, path, false); err != nil {
		return err
	}
	if _, err := h.AuthorizeHistory(ctx, path, true); err != nil {
		return err
	}
	boundRead, rErr := h.cfg.Paths.Bind(ctx, path, false)
	if rErr != nil {
		return &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "history_read_refused", Detail: rErr.Error()}
	}
	var existing []string
	if data, readErr := readBoundFileLimited(boundRead, h.cfg.MaxHistoryBytes); readErr == nil {
		if trimmed := strings.Trim(string(data), "\n"); trimmed != "" {
			existing = strings.Split(trimmed, "\n")
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	boundWrite, err := h.cfg.Paths.Bind(ctx, path, true)
	if err != nil {
		return &RefusalError{Code: "FZF_HISTORY_REFUSED", Effect: "history", Reason: "history_write_refused", Detail: err.Error()}
	}
	existing = append(existing, entry)
	if maxSize > 0 && len(existing) > maxSize {
		existing = existing[len(existing)-maxSize:]
	}
	content := strings.Join(existing, "\n") + "\n"
	if int64(len(content)) > h.cfg.MaxHistoryBytes {
		return &RefusalError{
			Code:   "FZF_HISTORY_REFUSED",
			Effect: "history",
			Reason: "history_budget_exceeded",
		}
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: boundWrite.Resolved.Root.Path, Rel: boundWrite.Resolved.ScopeRel},
		Source:   bytes.NewReader([]byte(content)),
		Mode:     0o600,
		BeforeCommit: func(_ fseffect.Target, _ fseffect.Result) error {
			return h.CheckCurrentAuthority(ctx)
		},
	})
	return err
}

// AuthorizeListen checks live local-network grants and root attachment.
func (h *HostAuthority) AuthorizeListen(ctx context.Context, addr fzf.HostListenAddr, unsafe bool) error {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	var grant confine.LocalNetworkGrant
	if h.cfg.LiveListenGrant != nil {
		grant = h.cfg.LiveListenGrant(ctx)
	} else {
		grant = tools.LocalNetworkGrantOf(h.cfg.ToolContext)
	}
	if !grant.Listen {
		return &RefusalError{Code: "FZF_LISTEN_REFUSED", Effect: "listen", Reason: "listen_not_granted"}
	}
	if !addr.IsLocal() {
		return &RefusalError{Code: "FZF_LISTEN_REFUSED", Effect: "listen", Reason: "remote_listen_not_granted"}
	}
	if addr.Sock == "" && len(grant.ListenPorts) > 0 {
		if addr.Port == 0 {
			return &RefusalError{
				Code:   "FZF_LISTEN_REFUSED",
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
			return &RefusalError{Code: "FZF_LISTEN_REFUSED", Effect: "listen", Reason: "listen_port_not_granted"}
		}
	}
	if addr.Sock != "" {
		if h.cfg.Paths == nil {
			return &RefusalError{Code: "FZF_LISTEN_REFUSED", Effect: "listen", Reason: "no_path_owner"}
		}
		if _, err := h.cfg.Paths.Bind(ctx, addr.Sock, true); err != nil {
			return &RefusalError{Code: "FZF_LISTEN_REFUSED", Effect: "listen", Reason: "socket_outside_root", Detail: err.Error()}
		}
	}
	if unsafe {
		return &RefusalError{Code: "FZF_LISTEN_REFUSED", Effect: "listen-unsafe", Reason: "listen_unsafe_not_granted"}
	}
	return nil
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
	if !h.cfg.AllowClipboard || h.cfg.ClipboardSink == nil {
		return &RefusalError{Code: "FZF_CLIPBOARD_REFUSED", Effect: "clipboard", Reason: "clipboard_not_granted"}
	}
	return nil
}

// AuthorizePopup requires explicit popup grant and live authority.
func (h *HostAuthority) AuthorizePopup(ctx context.Context, _ string) error {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return err
	}
	if !h.cfg.AllowPopup {
		return &RefusalError{Code: "FZF_POPUP_REFUSED", Effect: "popup", Reason: "popup_not_granted"}
	}
	return nil
}

// AuthorizeWalker binds the requested walker root through the held-path owner.
func (h *HostAuthority) AuthorizeWalker(ctx context.Context, root string) (string, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return "", err
	}
	if h.cfg.Paths == nil {
		return "", &RefusalError{Code: "FZF_WALKER_REFUSED", Effect: "walker", Reason: "no_path_owner"}
	}
	bound, err := h.cfg.Paths.Bind(ctx, root, false)
	if err != nil {
		return "", &RefusalError{Code: "FZF_WALKER_REFUSED", Effect: "walker", Reason: "walker_root_refused", Detail: err.Error()}
	}
	return bound.Resolved.Abs, nil
}

// WalkFiles traverses admitted directories through projectpaths.BoundDir
// (never raw filepath.WalkDir), enforcing host visibility, root attachment,
// entry count budgets, and output byte budgets.
func (h *HostAuthority) WalkFiles(ctx context.Context, roots []string, skip []string, wopts fzf.HostWalkerOpts) ([]string, error) {
	if err := h.CheckCurrentAuthority(ctx); err != nil {
		return nil, err
	}
	if h.cfg.Paths == nil {
		return nil, &RefusalError{Code: "FZF_WALKER_REFUSED", Effect: "walker", Reason: "no_path_owner"}
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	skipSet := make(map[string]struct{}, len(skip))
	for _, s := range skip {
		if s != "" {
			skipSet[s] = struct{}{}
		}
	}
	cwdAbs := h.cfg.Paths.Cwd().Abs
	var out []string
	var outBytes int64

	appendResult := func(absPath string) error {
		rel, err := filepath.Rel(cwdAbs, absPath)
		if err != nil {
			return nil //nolint:nilerr // skip entries that cannot be expressed relative to cwd
		}
		slashed := filepath.ToSlash(rel)
		if len(out)+1 > h.cfg.MaxWalkerEntries {
			return &RefusalError{Code: "FZF_WALKER_LIMIT", Effect: "walker", Reason: "entry_budget_exceeded"}
		}
		if outBytes+int64(len(slashed))+1 > h.cfg.MaxWalkerOutputBytes {
			return &RefusalError{Code: "FZF_WALKER_LIMIT", Effect: "walker", Reason: "output_budget_exceeded"}
		}
		out = append(out, slashed)
		outBytes += int64(len(slashed)) + 1
		return nil
	}

	var walkDir func(dir *projectpaths.BoundDir) error
	walkDir = func(dir *projectpaths.BoundDir) error {
		if err := h.CheckCurrentAuthority(ctx); err != nil {
			return err
		}
		names, err := dir.Names(projectpaths.DirectoryNames{IncludeHidden: wopts.Hidden})
		if err != nil {
			return nil //nolint:nilerr // skip unreadable subdirectories without aborting walk
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !wopts.Hidden && strings.HasPrefix(name, ".") {
				continue
			}
			if !dir.VisibleChild(name) {
				continue
			}
			child, stat, statErr := dir.StatChild(name)
			if statErr != nil {
				continue
			}
			if stat.Mode&os.ModeSymlink != 0 && !wopts.Follow {
				continue
			}
			if protectedpath.IsCredentialFile(child.Resolved.ScopeRel) {
				continue
			}
			if stat.Mode.IsDir() {
				if _, skipped := skipSet[name]; skipped {
					continue
				}
				if wopts.Dir {
					if err := appendResult(child.Resolved.Abs); err != nil {
						return err
					}
				}
				subDir, openErr := dir.OpenChildDirectory(name)
				if openErr != nil {
					continue
				}
				walkErr := walkDir(subDir)
				_ = subDir.Close()
				if walkErr != nil {
					return walkErr
				}
				continue
			}
			if wopts.File {
				if err := appendResult(child.Resolved.Abs); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, root := range roots {
		bound, err := h.cfg.Paths.Bind(ctx, root, false)
		if err != nil {
			return nil, &RefusalError{Code: "FZF_WALKER_REFUSED", Effect: "walker", Reason: "walker_root_refused", Detail: err.Error()}
		}
		dir, err := bound.OpenDir()
		if err != nil {
			return nil, &RefusalError{Code: "FZF_WALKER_REFUSED", Effect: "walker", Reason: "walker_open_refused", Detail: err.Error()}
		}
		walkErr := walkDir(dir)
		_ = dir.Close()
		if walkErr != nil {
			return nil, walkErr
		}
	}
	slices.Sort(out)
	return out, nil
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
			Code:   "FZF_FILE_BUDGET_EXCEEDED",
			Effect: "file",
			Reason: "file_budget_exceeded",
		}
	}
	return data, nil
}
