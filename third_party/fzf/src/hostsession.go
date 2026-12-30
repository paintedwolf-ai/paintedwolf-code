package fzf

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/junegunn/fzf/src/tui"
	"github.com/junegunn/fzf/src/util"
	"github.com/rivo/uniseg"
)

// HostListenAddr describes a parsed --listen / --listen-unsafe endpoint.
type HostListenAddr struct {
	Host string
	Port int
	Sock string
}

// IsLocal reports whether the listener binds only to loopback or a Unix socket.
func (a HostListenAddr) IsLocal() bool {
	return a.Host == "localhost" || a.Host == "127.0.0.1" || a.Host == "::1" || len(a.Sock) > 0
}

// ListenAddress returns the parsed listener address when --listen is enabled.
func (h *HostOptions) ListenAddress() (HostListenAddr, bool) {
	if h == nil || h.Options == nil || h.Options.ListenAddr == nil {
		return HostListenAddr{}, false
	}
	la := h.Options.ListenAddr
	return HostListenAddr{
		Host: la.host,
		Port: la.port,
		Sock: la.sock,
	}, true
}

// HostWalkerOpts carries --walker configuration for host-owned file discovery.
type HostWalkerOpts struct {
	File   bool
	Dir    bool
	Hidden bool
	Follow bool
}

// WalkerConfig returns the parsed walker roots, skip list, and flags.
func (h *HostOptions) WalkerConfig() ([]string, []string, HostWalkerOpts) {
	if h == nil || h.Options == nil {
		return nil, nil, HostWalkerOpts{File: true}
	}
	opts := h.Options
	return slices.Clone(opts.WalkerRoot), slices.Clone(opts.WalkerSkip), HostWalkerOpts{
		File:   opts.WalkerOpts.file,
		Dir:    opts.WalkerOpts.dir,
		Hidden: opts.WalkerOpts.hidden,
		Follow: opts.WalkerOpts.follow,
	}
}

// HostAction is an exported view of one parsed fzf bind/listener action.
type HostAction struct {
	Type   string
	Arg    string
	Effect bool
}

// ParseHostActions parses an fzf action list (used by --bind and --listen POST).
func ParseHostActions(spec string) ([]HostAction, error) {
	actions, err := parseSingleActionList(spec)
	if err != nil {
		return nil, err
	}
	out := make([]HostAction, 0, len(actions))
	for _, a := range actions {
		out = append(out, HostAction{
			Type:   a.t.String(),
			Arg:    a.a,
			Effect: isEffectActionType(a.t),
		})
	}
	return out, nil
}

// HostCallbacks isolates every side effect of an interactive fzf session behind
// host-owned adapters. Nil callbacks refuse the corresponding effect.
type HostCallbacks struct {
	ExecCommand    func(ctx context.Context, kind string, command string, env map[string]string) (stdout []byte, stderr []byte, exitCode int, err error)
	WalkFiles      func(ctx context.Context, roots []string, skip []string, opts HostWalkerOpts) ([]string, error)
	ReadHistory    func(ctx context.Context, path string) ([]string, error)
	AppendHistory  func(ctx context.Context, path string, entry string, maxSize int) error
	WriteClipboard func(ctx context.Context, text string) error
	OpenPopup      func(ctx context.Context, tmuxSpec string, args []string) ([]byte, int, error)
	StartListener  func(ctx context.Context, addr HostListenAddr, unsafe bool, apiKey string, onActions func(spec string) error, onState func() map[string]any) (io.Closer, string, error)
	CreateTempFile func(data []byte) (string, error)
	RemoveTempFile func(path string) error
	OnRefusal      func(kind string, reason string, err error)
}

type hostOutputPipe struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    bytes.Buffer
	closed bool
}

func newHostOutputPipe() *hostOutputPipe {
	p := &hostOutputPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *hostOutputPipe) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	n, err := p.buf.Write(data)
	p.cond.Broadcast()
	return n, err
}

func (p *hostOutputPipe) WriteString(s string) (int, error) {
	return p.Write([]byte(s))
}

func (p *hostOutputPipe) Read(dst []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.buf.Len() == 0 && !p.closed {
		p.cond.Wait()
	}
	if p.buf.Len() == 0 && p.closed {
		return 0, io.EOF
	}
	return p.buf.Read(dst)
}

func (p *hostOutputPipe) Close() error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		p.cond.Broadcast()
	}
	p.mu.Unlock()
	return nil
}

// HostSession runs one isolated interactive fzf terminal session with zero
// package-global state and zero ambient OS I/O.
type HostSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	opts      *HostOptions
	callbacks HostCallbacks

	out *hostOutputPipe

	mu           sync.Mutex
	cols         int
	rows         int
	query        string
	cursorPos    int
	prompt       string
	pointer      string
	marker       string
	ellipsis     string
	tabstop      int
	header       string
	headerLines  int
	previewCmd   string
	previewShown bool
	previewText  string
	previewLabel string
	borderLabel  string
	ghost        string

	allRecords [][]byte
	matched    []hostMatchedItem
	cursorIdx  int
	scrollOff  int
	selected   map[int32]int // record index -> selection order
	selectSeq  int

	keymap   map[tui.Event][]*action
	disabled map[tui.Event]bool

	historyLines []string
	historyIdx   int

	listenCloser io.Closer
	listenAddr   string
	tempFiles    []string
	refusals     []string

	env map[string]string

	settled  bool
	exitCode int
	exitErr  error
	done     chan struct{}
	closeMu  sync.Mutex
	closed   bool
	bgWG     sync.WaitGroup
}

type hostMatchedItem struct {
	raw     []byte
	display string
	output  string
	index   int32
	sortKey uint64
}

// NewHostSession starts a host-isolated interactive fzf session.
// Startup effects (--tmux, --history, --listen, FZF_DEFAULT_COMMAND, start binds)
// are evaluated through callbacks before returning.
func NewHostSession(ctx context.Context, opts *HostOptions, cols, rows int, input io.Reader, env map[string]string, callbacks HostCallbacks) (*HostSession, error) {
	if opts == nil || opts.Options == nil {
		return nil, errors.New("fzf host options required")
	}
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}

	// Popup helper (--tmux) runs through the host popup callback before any TUI.
	if opts.HasTmux {
		if callbacks.OpenPopup == nil {
			err := errors.New("fzf --tmux popup helper refused: no popup capability granted")
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("popup", "no_capability", err)
			}
			return nil, err
		}
		popupOut, code, err := callbacks.OpenPopup(ctx, formatTmuxSpec(opts.Options.Tmux), nil)
		if err != nil {
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("popup", "popup_failed", err)
			}
			return nil, err
		}
		// Popup completed synchronously; emit captured output and return an already-settled session.
		out := newHostOutputPipe()
		if len(popupOut) > 0 {
			_, _ = out.Write(popupOut)
		}
		_ = out.Close()
		s := &HostSession{
			opts:     opts,
			out:      out,
			settled:  true,
			exitCode: code,
			done:     make(chan struct{}),
		}
		close(s.done)
		return s, nil
	}

	sessCtx, cancel := context.WithCancel(ctx)
	outPipe := newHostOutputPipe()

	o := opts.Options
	prompt := o.Prompt
	if prompt == "" {
		prompt = "> "
	}
	pointer := ">"
	if o.Pointer != nil && *o.Pointer != "" {
		pointer = *o.Pointer
	}
	marker := ">"
	if o.Marker != nil && *o.Marker != "" {
		marker = *o.Marker
	}

	envCopy := make(map[string]string, len(env))
	for k, v := range env {
		envCopy[k] = v
	}

	keymap := make(map[tui.Event][]*action, len(o.Keymap))
	for k, v := range o.Keymap {
		keymap[k] = slices.Clone(v)
	}

	s := &HostSession{
		ctx:          sessCtx,
		cancel:       cancel,
		opts:         opts,
		callbacks:    callbacks,
		out:          outPipe,
		cols:         cols,
		rows:         rows,
		query:        opts.Query,
		cursorPos:    len([]rune(opts.Query)),
		prompt:       prompt,
		pointer:      pointer,
		marker:       marker,
		ellipsis:     hostEllipsis(o),
		tabstop:      max(o.Tabstop, 1),
		header:       strings.Join(o.Header, "\n"),
		headerLines:  o.HeaderLines,
		previewCmd:   opts.PreviewCommand,
		previewShown: opts.HasPreview && !o.Preview.hidden,
		previewLabel: o.PreviewLabel.label,
		borderLabel:  o.BorderLabel.label,
		ghost:        o.Ghost,
		selected:     make(map[int32]int),
		keymap:       keymap,
		disabled:     make(map[tui.Event]bool),
		env:          envCopy,
		done:         make(chan struct{}),
	}

	// 1. History admission & initial load.
	if opts.HistoryPath != "" {
		if callbacks.ReadHistory == nil {
			cancel()
			_ = outPipe.Close()
			err := fmt.Errorf("fzf --history %q refused: no history capability granted", opts.HistoryPath)
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("history", "no_capability", err)
			}
			return nil, err
		}
		lines, err := callbacks.ReadHistory(sessCtx, opts.HistoryPath)
		if err != nil {
			cancel()
			_ = outPipe.Close()
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("history", "read_denied", err)
			}
			return nil, err
		}
		s.historyLines = append(slices.Clone(lines), "")
		s.historyIdx = len(s.historyLines) - 1
	}

	// 2. Listener admission & startup.
	if addr, ok := opts.ListenAddress(); ok {
		apiKey := envCopy["FZF_API_KEY"]
		if !addr.IsLocal() && apiKey == "" {
			cancel()
			_ = outPipe.Close()
			err := errors.New("FZF_API_KEY is required to allow remote access")
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("listen", "missing_api_key", err)
			}
			return nil, err
		}
		if callbacks.StartListener == nil {
			cancel()
			_ = outPipe.Close()
			err := errors.New("fzf --listen refused: no listener capability granted")
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("listen", "no_capability", err)
			}
			return nil, err
		}
		closer, boundAddr, err := callbacks.StartListener(
			sessCtx,
			addr,
			opts.ListenUnsafe,
			apiKey,
			func(spec string) error {
				return s.ApplyListenerActions(spec)
			},
			func() map[string]any {
				return s.State()
			},
		)
		if err != nil {
			cancel()
			_ = outPipe.Close()
			if callbacks.OnRefusal != nil {
				callbacks.OnRefusal("listen", "listen_denied", err)
			}
			return nil, err
		}
		s.listenCloser = closer
		s.listenAddr = boundAddr
	}

	// 3. Load initial items from input stream, FZF_DEFAULT_COMMAND, or walker.
	if err := s.loadInitialItems(input); err != nil {
		s.cleanupResources()
		cancel()
		_ = outPipe.Close()
		return nil, err
	}

	// 4. Filter initial items and run start/load bindings.
	s.mu.Lock()
	s.refilterLocked()
	s.mu.Unlock()

	if actions, ok := s.keymap[tui.Start.AsEvent()]; ok && len(actions) > 0 {
		s.runActions(actions, false)
	}
	if actions, ok := s.keymap[tui.Load.AsEvent()]; ok && len(actions) > 0 {
		s.runActions(actions, false)
	}

	// Check --exit-0 / --select-1 after initial load.
	s.mu.Lock()
	if !s.settled {
		if o.Exit0 && len(s.matched) == 0 {
			s.settleLocked(ExitNoMatch, nil, "")
		} else if o.Select1 && len(s.matched) == 1 {
			out := s.buildAcceptOutputLocked("")
			s.settleLocked(ExitOk, nil, out)
		}
	}
	settled := s.settled
	s.mu.Unlock()

	if !settled {
		// Refresh initial preview if enabled.
		if s.previewShown && s.previewCmd != "" {
			s.refreshPreview()
		}
		s.render()
	}

	// Watch context cancellation for clean Stop settlement.
	go func() {
		select {
		case <-sessCtx.Done():
			s.abort(ExitInterrupt)
		case <-s.done:
		}
	}()

	return s, nil
}

func formatTmuxSpec(t *tmuxOptions) string {
	if t == nil {
		return ""
	}
	return fmt.Sprintf("width=%v,height=%v", t.width, t.height)
}

func (s *HostSession) loadInitialItems(input io.Reader) error {
	delim := byte('\n')
	if s.opts.ReadZero {
		delim = 0
	}
	if input != nil {
		records, err := readAllRecords(input, delim, s.opts.Tail)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.allRecords = records
		s.mu.Unlock()
		return nil
	}

	if s.opts.DefaultCommand != "" {
		if s.callbacks.ExecCommand == nil {
			err := errors.New("FZF_DEFAULT_COMMAND refused: no command execution capability granted")
			if s.callbacks.OnRefusal != nil {
				s.callbacks.OnRefusal("default-command", "no_capability", err)
			}
			return err
		}
		stdout, _, _, err := s.callbacks.ExecCommand(s.ctx, "default-command", s.opts.DefaultCommand, s.sessionEnvLocked())
		if err != nil {
			if s.callbacks.OnRefusal != nil {
				s.callbacks.OnRefusal("default-command", "exec_denied", err)
			}
			return err
		}
		records, err := readAllRecords(bytes.NewReader(stdout), delim, s.opts.Tail)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.allRecords = records
		s.mu.Unlock()
		return nil
	}

	if s.callbacks.WalkFiles != nil {
		roots, skip, wopts := s.opts.WalkerConfig()
		files, err := s.callbacks.WalkFiles(s.ctx, roots, skip, wopts)
		if err != nil {
			return err
		}
		records := make([][]byte, 0, len(files))
		for _, f := range files {
			records = append(records, []byte(f))
		}
		s.mu.Lock()
		s.allRecords = records
		s.mu.Unlock()
	}
	return nil
}

func readAllRecords(r io.Reader, delim byte, tail int) ([][]byte, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var records [][]byte
	for {
		line, err := br.ReadBytes(delim)
		if len(line) > 0 {
			if line[len(line)-1] == delim {
				line = line[:len(line)-1]
			}
			if delim == '\n' && len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			records = append(records, line)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if tail > 0 && len(records) > tail {
		records = records[len(records)-tail:]
	}
	return records, nil
}

// Read implements io.Reader for the PTY output stream.
func (s *HostSession) Read(p []byte) (int, error) {
	return s.out.Read(p)
}

// Write implements io.Writer for the PTY input stream (keystrokes and control sequences).
func (s *HostSession) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	s.mu.Unlock()

	events := parseTerminalInputEvents(p)
	for _, ev := range events {
		s.mu.Lock()
		done := s.settled
		s.mu.Unlock()
		if done {
			break
		}
		s.handleEvent(ev)
	}
	return len(p), nil
}

// Resize updates the terminal dimensions and redraws the screen.
func (s *HostSession) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return nil
	}
	s.cols = cols
	s.rows = rows
	s.mu.Unlock()
	s.render()
	return nil
}

// Wait blocks until the session terminates and returns its exit code and error.
func (s *HostSession) Wait() (int, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCode, s.exitErr
}

// Kill aborts the session with exit code 130 and cleans up all resources.
func (s *HostSession) Kill() {
	s.abort(ExitInterrupt)
}

// Close aborts the session (if still running) and releases all resources.
func (s *HostSession) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()

	s.abort(ExitInterrupt)
	s.bgWG.Wait()
	s.cleanupResources()
	_ = s.out.Close()
	return nil
}

// ListenAddr returns the bound listener address, if --listen is active.
func (s *HostSession) ListenAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listenAddr
}

// Refusals returns recorded effect refusal diagnostics for this session.
func (s *HostSession) Refusals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.refusals)
}

// State returns a snapshot of the session state (also served by HTTP GET /).
func (s *HostSession) State() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	var currentText string
	if s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
		currentText = s.matched[s.cursorIdx].output
	}
	selectedItems := s.selectedItemsLocked()
	selectedTexts := make([]string, 0, len(selectedItems))
	for _, it := range selectedItems {
		selectedTexts = append(selectedTexts, it.output)
	}
	return map[string]any{
		"query":       s.query,
		"position":    s.cursorIdx,
		"current":     currentText,
		"matched":     len(s.matched),
		"total":       len(s.allRecords),
		"selected":    selectedTexts,
		"prompt":      s.prompt,
		"header":      s.header,
		"preview":     s.previewText,
		"listen_addr": s.listenAddr,
	}
}

// ApplyListenerActions parses and executes an action list received from --listen.
// Without --listen-unsafe, command-bearing actions are rejected before dispatch.
func (s *HostSession) ApplyListenerActions(spec string) error {
	actions, err := parseSingleActionList(spec)
	if err != nil {
		return err
	}
	if !s.opts.ListenUnsafe {
		for _, a := range actions {
			if isEffectActionType(a.t) {
				refErr := fmt.Errorf("listener action %s requires --listen-unsafe", a.t.String())
				s.recordRefusal("listen-action", "unsafe_required", refErr)
				return refErr
			}
		}
	}
	return s.runActions(actions, true)
}

func (s *HostSession) recordRefusal(kind, reason string, err error) {
	s.mu.Lock()
	s.refusals = append(s.refusals, fmt.Sprintf("%s:%s:%v", kind, reason, err))
	s.mu.Unlock()
	if s.callbacks.OnRefusal != nil {
		s.callbacks.OnRefusal(kind, reason, err)
	}
}

func (s *HostSession) abort(code int) {
	s.mu.Lock()
	if !s.settled {
		s.settleLocked(code, nil, "")
	}
	s.mu.Unlock()
}

func (s *HostSession) settleLocked(code int, err error, finalOutput string) {
	if s.settled {
		return
	}
	s.settled = true
	s.exitCode = code
	s.exitErr = err

	// Clear screen and emit final accepted output (if any) before closing pipe.
	if finalOutput != "" {
		_, _ = s.out.WriteString("\x1b[2J\x1b[H" + finalOutput)
	}
	_ = s.out.Close()
	if s.cancel != nil {
		s.cancel()
	}
	close(s.done)

	// Clean up listeners and temp files promptly on settlement.
	go s.cleanupResources()
}

func (s *HostSession) cleanupResources() {
	s.mu.Lock()
	closer := s.listenCloser
	s.listenCloser = nil
	temps := s.tempFiles
	s.tempFiles = nil
	s.mu.Unlock()

	if closer != nil {
		_ = closer.Close()
	}
	for _, path := range temps {
		if s.callbacks.RemoveTempFile != nil {
			_ = s.callbacks.RemoveTempFile(path)
		}
	}
}

func (s *HostSession) handleEvent(ev tui.Event) {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return
	}
	// Check --expect keys first.
	if len(s.opts.Options.Expect) > 0 {
		if expectName, ok := s.opts.Options.Expect[ev]; ok {
			out := s.buildAcceptOutputLocked(expectName)
			s.settleLocked(ExitOk, nil, out)
			s.mu.Unlock()
			return
		}
	}

	disabled := s.disabled[ev]
	actions, hasBind := s.keymap[ev]
	s.mu.Unlock()

	if disabled {
		return
	}
	if hasBind && len(actions) > 0 {
		_ = s.runActions(actions, false)
		return
	}

	// Default key handling when not overridden by keymap.
	switch ev.Type {
	case tui.Rune:
		s.insertRune(ev.Char)
	case tui.Enter:
		s.runActions([]*action{{t: actAccept}}, false)
	case tui.Esc, tui.CtrlC, tui.CtrlG, tui.CtrlQ:
		s.runActions([]*action{{t: actAbort}}, false)
	case tui.Up, tui.CtrlK, tui.CtrlP:
		s.runActions([]*action{{t: actUp}}, false)
	case tui.Down, tui.CtrlJ, tui.CtrlN:
		s.runActions([]*action{{t: actDown}}, false)
	case tui.Tab:
		s.runActions([]*action{{t: actToggleDown}}, false)
	case tui.ShiftTab:
		s.runActions([]*action{{t: actToggleUp}}, false)
	case tui.Backspace, tui.CtrlH:
		s.runActions([]*action{{t: actBackwardDeleteChar}}, false)
	case tui.Delete, tui.CtrlD:
		s.runActions([]*action{{t: actDeleteChar}}, false)
	case tui.Left, tui.CtrlB:
		s.runActions([]*action{{t: actBackwardChar}}, false)
	case tui.Right, tui.CtrlF:
		s.runActions([]*action{{t: actForwardChar}}, false)
	case tui.Home, tui.CtrlA:
		s.runActions([]*action{{t: actBeginningOfLine}}, false)
	case tui.End, tui.CtrlE:
		s.runActions([]*action{{t: actEndOfLine}}, false)
	case tui.CtrlU:
		s.runActions([]*action{{t: actUnixLineDiscard}}, false)
	case tui.CtrlW:
		s.runActions([]*action{{t: actUnixWordRubout}}, false)
	case tui.PageUp:
		s.runActions([]*action{{t: actPageUp}}, false)
	case tui.PageDown:
		s.runActions([]*action{{t: actPageDown}}, false)
	}
}

func (s *HostSession) insertRune(r rune) {
	s.mu.Lock()
	runes := []rune(s.query)
	pos := min(max(s.cursorPos, 0), len(runes))
	next := make([]rune, 0, len(runes)+1)
	next = append(next, runes[:pos]...)
	next = append(next, r)
	next = append(next, runes[pos:]...)
	s.query = string(next)
	s.cursorPos = pos + 1
	s.refilterLocked()
	changeActions := s.keymap[tui.Change.AsEvent()]
	s.mu.Unlock()

	if len(changeActions) > 0 {
		_ = s.runActions(changeActions, false)
	}
	if s.previewShown && s.previewCmd != "" {
		s.refreshPreview()
	}
	s.render()
}

func (s *HostSession) runActions(actions []*action, fromListener bool) error {
	var firstErr error
	changedQuery := false
	changedFocus := false
	needsRender := false

	for _, a := range actions {
		s.mu.Lock()
		if s.settled {
			s.mu.Unlock()
			return firstErr
		}
		s.mu.Unlock()

		switch a.t {
		case actIgnore:
		case actAbort:
			s.abort(ExitInterrupt)
			return firstErr
		case actCancel:
			s.mu.Lock()
			if s.query != "" {
				s.query = ""
				s.cursorPos = 0
				s.refilterLocked()
				changedQuery = true
				needsRender = true
				s.mu.Unlock()
			} else {
				s.settleLocked(ExitInterrupt, nil, "")
				s.mu.Unlock()
				return firstErr
			}
		case actAccept, actAcceptNonEmpty, actAcceptOrPrintQuery:
			s.mu.Lock()
			if a.t == actAcceptNonEmpty && len(s.matched) == 0 && len(s.selected) == 0 {
				s.mu.Unlock()
				continue
			}
			queryCopy := s.query
			historyPath := s.opts.HistoryPath
			historyMax := s.opts.HistoryMax
			var out string
			code := ExitOk
			if len(s.matched) == 0 && len(s.selected) == 0 {
				if a.t == actAcceptOrPrintQuery {
					sep := s.printSepLocked()
					out = s.query + sep
				} else {
					code = ExitNoMatch
				}
			} else {
				out = s.buildAcceptOutputLocked("")
			}
			s.mu.Unlock()

			if historyPath != "" && queryCopy != "" && s.callbacks.AppendHistory != nil {
				if err := s.callbacks.AppendHistory(s.ctx, historyPath, queryCopy, historyMax); err != nil {
					s.recordRefusal("history", "write_denied", err)
					if firstErr == nil {
						firstErr = err
					}
				}
			}

			s.mu.Lock()
			s.settleLocked(code, nil, out)
			s.mu.Unlock()
			return firstErr

		case actUp:
			s.mu.Lock()
			if s.cursorIdx > 0 {
				s.cursorIdx--
				changedFocus = true
				needsRender = true
			}
			s.mu.Unlock()
		case actDown:
			s.mu.Lock()
			if s.cursorIdx+1 < len(s.matched) {
				s.cursorIdx++
				changedFocus = true
				needsRender = true
			}
			s.mu.Unlock()
		case actFirst:
			s.mu.Lock()
			if len(s.matched) > 0 {
				s.cursorIdx = 0
				changedFocus = true
				needsRender = true
			}
			s.mu.Unlock()
		case actLast:
			s.mu.Lock()
			if len(s.matched) > 0 {
				s.cursorIdx = len(s.matched) - 1
				changedFocus = true
				needsRender = true
			}
			s.mu.Unlock()
		case actPageUp:
			s.mu.Lock()
			step := max(1, s.listHeightLocked())
			s.cursorIdx = max(0, s.cursorIdx-step)
			changedFocus = true
			needsRender = true
			s.mu.Unlock()
		case actPageDown:
			s.mu.Lock()
			step := max(1, s.listHeightLocked())
			if len(s.matched) > 0 {
				s.cursorIdx = min(len(s.matched)-1, s.cursorIdx+step)
			}
			changedFocus = true
			needsRender = true
			s.mu.Unlock()
		case actPosition:
			s.mu.Lock()
			if pos, err := strconv.Atoi(strings.TrimSpace(a.a)); err == nil && len(s.matched) > 0 {
				if pos > 0 {
					s.cursorIdx = min(pos-1, len(s.matched)-1)
				} else if pos < 0 {
					s.cursorIdx = max(0, len(s.matched)+pos)
				}
				changedFocus = true
				needsRender = true
			}
			s.mu.Unlock()

		case actToggle, actToggleDown, actToggleUp, actToggleIn, actToggleOut:
			s.mu.Lock()
			if s.opts.Options.Multi > 0 && s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
				idx := s.matched[s.cursorIdx].index
				if _, ok := s.selected[idx]; ok {
					delete(s.selected, idx)
				} else if len(s.selected) < s.opts.Options.Multi {
					s.selectSeq++
					s.selected[idx] = s.selectSeq
				}
				if (a.t == actToggleDown || a.t == actToggleIn) && s.cursorIdx+1 < len(s.matched) {
					s.cursorIdx++
					changedFocus = true
				} else if (a.t == actToggleUp || a.t == actToggleOut) && s.cursorIdx > 0 {
					s.cursorIdx--
					changedFocus = true
				}
				needsRender = true
			}
			s.mu.Unlock()

		case actSelect:
			s.mu.Lock()
			if s.opts.Options.Multi > 0 && s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
				idx := s.matched[s.cursorIdx].index
				if _, ok := s.selected[idx]; !ok && len(s.selected) < s.opts.Options.Multi {
					s.selectSeq++
					s.selected[idx] = s.selectSeq
					needsRender = true
				}
			}
			s.mu.Unlock()
		case actDeselect:
			s.mu.Lock()
			if s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
				delete(s.selected, s.matched[s.cursorIdx].index)
				needsRender = true
			}
			s.mu.Unlock()
		case actSelectAll:
			s.mu.Lock()
			if s.opts.Options.Multi > 0 {
				for _, m := range s.matched {
					if _, ok := s.selected[m.index]; !ok && len(s.selected) < s.opts.Options.Multi {
						s.selectSeq++
						s.selected[m.index] = s.selectSeq
					}
				}
				needsRender = true
			}
			s.mu.Unlock()
		case actDeselectAll, actClearSelection:
			s.mu.Lock()
			clear(s.selected)
			needsRender = true
			s.mu.Unlock()
		case actToggleAll:
			s.mu.Lock()
			if s.opts.Options.Multi > 0 {
				for _, m := range s.matched {
					if _, ok := s.selected[m.index]; ok {
						delete(s.selected, m.index)
					} else if len(s.selected) < s.opts.Options.Multi {
						s.selectSeq++
						s.selected[m.index] = s.selectSeq
					}
				}
				needsRender = true
			}
			s.mu.Unlock()

		case actClearQuery:
			s.mu.Lock()
			s.query = ""
			s.cursorPos = 0
			s.refilterLocked()
			changedQuery = true
			needsRender = true
			s.mu.Unlock()
		case actChangeQuery:
			s.mu.Lock()
			s.query = a.a
			s.cursorPos = len([]rune(a.a))
			s.refilterLocked()
			changedQuery = true
			needsRender = true
			s.mu.Unlock()
		case actPut:
			s.mu.Lock()
			runes := []rune(s.query)
			pos := min(max(s.cursorPos, 0), len(runes))
			ins := []rune(a.a)
			next := make([]rune, 0, len(runes)+len(ins))
			next = append(next, runes[:pos]...)
			next = append(next, ins...)
			next = append(next, runes[pos:]...)
			s.query = string(next)
			s.cursorPos = pos + len(ins)
			s.refilterLocked()
			changedQuery = true
			needsRender = true
			s.mu.Unlock()
		case actReplaceQuery:
			s.mu.Lock()
			if s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
				s.query = s.matched[s.cursorIdx].output
				s.cursorPos = len([]rune(s.query))
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()
		case actBackwardChar:
			s.mu.Lock()
			if s.cursorPos > 0 {
				s.cursorPos--
				needsRender = true
			}
			s.mu.Unlock()
		case actForwardChar:
			s.mu.Lock()
			if s.cursorPos < len([]rune(s.query)) {
				s.cursorPos++
				needsRender = true
			}
			s.mu.Unlock()
		case actBeginningOfLine:
			s.mu.Lock()
			s.cursorPos = 0
			needsRender = true
			s.mu.Unlock()
		case actEndOfLine:
			s.mu.Lock()
			s.cursorPos = len([]rune(s.query))
			needsRender = true
			s.mu.Unlock()
		case actBackwardDeleteChar, actBackwardDeleteCharEof:
			s.mu.Lock()
			runes := []rune(s.query)
			if s.cursorPos > 0 && s.cursorPos <= len(runes) {
				s.query = string(append(runes[:s.cursorPos-1], runes[s.cursorPos:]...))
				s.cursorPos--
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()
		case actDeleteChar, actDeleteCharEof:
			s.mu.Lock()
			runes := []rune(s.query)
			if s.cursorPos >= 0 && s.cursorPos < len(runes) {
				s.query = string(append(runes[:s.cursorPos], runes[s.cursorPos+1:]...))
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()
		case actUnixLineDiscard:
			s.mu.Lock()
			runes := []rune(s.query)
			if s.cursorPos > 0 && s.cursorPos <= len(runes) {
				s.query = string(runes[s.cursorPos:])
				s.cursorPos = 0
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()
		case actUnixWordRubout:
			s.mu.Lock()
			runes := []rune(s.query)
			pos := min(max(s.cursorPos, 0), len(runes))
			i := pos
			for i > 0 && runes[i-1] == ' ' {
				i--
			}
			for i > 0 && runes[i-1] != ' ' {
				i--
			}
			if i != pos {
				s.query = string(append(runes[:i], runes[pos:]...))
				s.cursorPos = i
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()

		case actChangePrompt:
			s.mu.Lock()
			s.prompt = a.a
			needsRender = true
			s.mu.Unlock()
		case actChangeHeader:
			s.mu.Lock()
			s.header = a.a
			needsRender = true
			s.mu.Unlock()
		case actChangePreviewLabel:
			s.mu.Lock()
			s.previewLabel = a.a
			needsRender = true
			s.mu.Unlock()
		case actChangeBorderLabel:
			s.mu.Lock()
			s.borderLabel = a.a
			needsRender = true
			s.mu.Unlock()
		case actChangeGhost:
			s.mu.Lock()
			s.ghost = a.a
			needsRender = true
			s.mu.Unlock()
		case actTogglePreview:
			s.mu.Lock()
			s.previewShown = !s.previewShown
			needsRender = true
			s.mu.Unlock()
		case actShowPreview:
			s.mu.Lock()
			s.previewShown = true
			needsRender = true
			s.mu.Unlock()
		case actHidePreview:
			s.mu.Lock()
			s.previewShown = false
			needsRender = true
			s.mu.Unlock()

		case actPrevHistory:
			s.mu.Lock()
			if len(s.historyLines) > 0 && s.historyIdx > 0 {
				s.historyIdx--
				s.query = s.historyLines[s.historyIdx]
				s.cursorPos = len([]rune(s.query))
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()
		case actNextHistory:
			s.mu.Lock()
			if len(s.historyLines) > 0 && s.historyIdx+1 < len(s.historyLines) {
				s.historyIdx++
				s.query = s.historyLines[s.historyIdx]
				s.cursorPos = len([]rune(s.query))
				s.refilterLocked()
				changedQuery = true
				needsRender = true
			}
			s.mu.Unlock()

		case actTrigger:
			for _, keyName := range strings.Split(a.a, "+") {
				keyName = strings.TrimSpace(keyName)
				if keyName == "" {
					continue
				}
				parsed, _, err := parseKeyChords(keyName, "trigger")
				if err != nil {
					continue
				}
				for ev := range parsed {
					s.mu.Lock()
					subActions := slices.Clone(s.keymap[ev])
					s.mu.Unlock()
					if len(subActions) > 0 {
						if err := s.runActions(subActions, fromListener); err != nil && firstErr == nil {
							firstErr = err
						}
					}
				}
			}

		case actUnbind:
			if parsed, _, err := parseKeyChords(a.a, "unbind"); err == nil {
				s.mu.Lock()
				for ev := range parsed {
					s.disabled[ev] = true
				}
				s.mu.Unlock()
			}
		case actRebind:
			if parsed, _, err := parseKeyChords(a.a, "rebind"); err == nil {
				s.mu.Lock()
				for ev := range parsed {
					delete(s.disabled, ev)
				}
				s.mu.Unlock()
			}

		case actPrintQuery:
			s.mu.Lock()
			sep := s.printSepLocked()
			s.settleLocked(ExitOk, nil, s.query+sep)
			s.mu.Unlock()
			return firstErr

		// --- Effect-bearing actions (all reauthorized via HostCallbacks) ---
		case actPreview, actChangePreview:
			if a.t == actChangePreview {
				s.mu.Lock()
				s.previewCmd = a.a
				s.previewShown = a.a != ""
				s.mu.Unlock()
			}
			if err := s.runPreviewCommand(a.a); err != nil && firstErr == nil {
				firstErr = err
			}
			needsRender = true

		case actRefreshPreview:
			if err := s.refreshPreview(); err != nil && firstErr == nil {
				firstErr = err
			}
			needsRender = true

		case actReload, actReloadSync:
			if err := s.runReload(a.t.String(), a.a); err != nil && firstErr == nil {
				firstErr = err
			}
			needsRender = true

		case actExecute, actExecuteSilent, actExecuteMulti:
			if err := s.runExecute(a.t.String(), a.a, a.t == actExecuteMulti); err != nil && firstErr == nil {
				firstErr = err
			}
			needsRender = true

		case actBecome:
			if err := s.runBecome(a.a); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				needsRender = true
			} else {
				return firstErr
			}

		case actTransform, actTransformQuery, actTransformPrompt, actTransformHeader,
			actTransformPreviewLabel, actTransformBorderLabel, actTransformGhost,
			actBgTransform, actBgTransformQuery, actBgTransformPrompt, actBgTransformHeader:
			if err := s.runTransform(a.t, a.a, fromListener); err != nil && firstErr == nil {
				firstErr = err
			}
			needsRender = true
		}
	}

	if changedQuery {
		s.mu.Lock()
		changeActions := slices.Clone(s.keymap[tui.Change.AsEvent()])
		s.mu.Unlock()
		if len(changeActions) > 0 {
			_ = s.runActions(changeActions, fromListener)
		}
	}
	if changedFocus {
		s.mu.Lock()
		focusActions := slices.Clone(s.keymap[tui.Focus.AsEvent()])
		s.mu.Unlock()
		if len(focusActions) > 0 {
			_ = s.runActions(focusActions, fromListener)
		}
	}
	if (changedQuery || changedFocus) && s.previewShown && s.previewCmd != "" {
		_ = s.refreshPreview()
	}
	if needsRender {
		s.render()
	}
	return firstErr
}

func (s *HostSession) refreshPreview() error {
	s.mu.Lock()
	cmd := s.previewCmd
	s.mu.Unlock()
	if cmd == "" {
		return nil
	}
	return s.runPreviewCommand(cmd)
}

func (s *HostSession) runPreviewCommand(template string) error {
	if template == "" {
		return nil
	}
	expanded, temps, err := s.expandPlaceholders(template, false)
	defer s.cleanupTempFiles(temps)
	if err != nil {
		return err
	}
	if s.callbacks.ExecCommand == nil {
		refErr := errors.New("preview refused: no command execution capability granted")
		s.recordRefusal("preview", "no_capability", refErr)
		s.mu.Lock()
		s.previewText = "[preview refused]"
		s.mu.Unlock()
		return refErr
	}
	stdout, stderr, _, err := s.callbacks.ExecCommand(s.ctx, "preview", expanded, s.sessionEnv())
	if err != nil {
		s.recordRefusal("preview", "exec_denied", err)
		s.mu.Lock()
		s.previewText = "[preview refused: " + err.Error() + "]"
		s.mu.Unlock()
		return err
	}
	text := string(stdout)
	if text == "" && len(stderr) > 0 {
		text = string(stderr)
	}
	s.mu.Lock()
	s.previewText = strings.TrimRight(text, "\r\n")
	s.mu.Unlock()
	return nil
}

func (s *HostSession) runReload(kind, template string) error {
	expanded, temps, err := s.expandPlaceholders(template, false)
	defer s.cleanupTempFiles(temps)
	if err != nil {
		return err
	}
	if s.callbacks.ExecCommand == nil {
		refErr := fmt.Errorf("%s refused: no command execution capability granted", kind)
		s.recordRefusal("reload", "no_capability", refErr)
		return refErr
	}
	stdout, _, _, err := s.callbacks.ExecCommand(s.ctx, kind, expanded, s.sessionEnv())
	if err != nil {
		s.recordRefusal("reload", "exec_denied", err)
		return err
	}
	delim := byte('\n')
	if s.opts.ReadZero {
		delim = 0
	}
	records, err := readAllRecords(bytes.NewReader(stdout), delim, s.opts.Tail)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.allRecords = records
	clear(s.selected)
	s.cursorIdx = 0
	s.refilterLocked()
	s.mu.Unlock()
	return nil
}

func (s *HostSession) runExecute(kind, template string, forcePlus bool) error {
	expanded, temps, err := s.expandPlaceholders(template, forcePlus)
	defer s.cleanupTempFiles(temps)
	if err != nil {
		return err
	}
	if s.callbacks.ExecCommand == nil {
		refErr := fmt.Errorf("%s refused: no command execution capability granted", kind)
		s.recordRefusal("execute", "no_capability", refErr)
		return refErr
	}
	_, _, _, err = s.callbacks.ExecCommand(s.ctx, kind, expanded, s.sessionEnv())
	if err != nil {
		s.recordRefusal("execute", "exec_denied", err)
		return err
	}
	return nil
}

func (s *HostSession) runBecome(template string) error {
	expanded, temps, err := s.expandPlaceholders(template, false)
	defer s.cleanupTempFiles(temps)
	if err != nil {
		return err
	}
	if s.callbacks.ExecCommand == nil {
		refErr := errors.New("become refused: no command execution capability granted")
		s.recordRefusal("become", "no_capability", refErr)
		return refErr
	}
	stdout, _, code, err := s.callbacks.ExecCommand(s.ctx, "become", expanded, s.sessionEnv())
	if err != nil {
		s.recordRefusal("become", "exec_denied", err)
		return err
	}
	s.mu.Lock()
	s.settleLocked(code, nil, string(stdout))
	s.mu.Unlock()
	return nil
}

func (s *HostSession) runTransform(t actionType, template string, fromListener bool) error {
	expanded, temps, err := s.expandPlaceholders(template, false)
	defer s.cleanupTempFiles(temps)
	if err != nil {
		return err
	}
	if s.callbacks.ExecCommand == nil {
		refErr := fmt.Errorf("%s refused: no command execution capability granted", t.String())
		s.recordRefusal("transform", "no_capability", refErr)
		return refErr
	}
	stdout, _, _, err := s.callbacks.ExecCommand(s.ctx, t.String(), expanded, s.sessionEnv())
	if err != nil {
		s.recordRefusal("transform", "exec_denied", err)
		return err
	}
	out := strings.TrimRight(string(stdout), "\r\n")
	switch t {
	case actTransform, actBgTransform:
		if out == "" {
			return nil
		}
		subActions, parseErr := parseSingleActionList(out)
		if parseErr != nil {
			return parseErr
		}
		return s.runActions(subActions, fromListener)
	case actTransformQuery, actBgTransformQuery:
		s.mu.Lock()
		s.query = out
		s.cursorPos = len([]rune(out))
		s.refilterLocked()
		s.mu.Unlock()
	case actTransformPrompt, actBgTransformPrompt:
		s.mu.Lock()
		s.prompt = out
		s.mu.Unlock()
	case actTransformHeader, actBgTransformHeader:
		s.mu.Lock()
		s.header = out
		s.mu.Unlock()
	case actTransformPreviewLabel:
		s.mu.Lock()
		s.previewLabel = out
		s.mu.Unlock()
	case actTransformBorderLabel:
		s.mu.Lock()
		s.borderLabel = out
		s.mu.Unlock()
	case actTransformGhost:
		s.mu.Lock()
		s.ghost = out
		s.mu.Unlock()
	}
	return nil
}

func (s *HostSession) expandPlaceholders(template string, forcePlus bool) (string, []string, error) {
	s.mu.Lock()
	query := s.query
	var cur *hostMatchedItem
	if s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
		item := s.matched[s.cursorIdx]
		cur = &item
	}
	sel := s.selectedItemsLocked()
	if len(sel) == 0 && cur != nil {
		sel = []hostMatchedItem{*cur}
	}
	delim := s.opts.Options.Delimiter
	sep := s.printSepLocked()
	s.mu.Unlock()

	var createdTemps []string
	var expandErr error
	replaced := placeholder.ReplaceAllStringFunc(template, func(match string) string {
		if expandErr != nil {
			return match
		}
		escaped, inner, flags := parsePlaceholder(match)
		if escaped {
			return inner
		}
		if inner == "{q}" || inner == "{fzf:query}" {
			return quoteHostArg(query)
		}
		items := make([]hostMatchedItem, 0, 1)
		if flags.plus || forcePlus {
			items = sel
		} else if cur != nil {
			items = append(items, *cur)
		}
		vals := make([]string, 0, len(items))
		for _, it := range items {
			var val string
			switch {
			case flags.number:
				val = strconv.Itoa(int(it.index))
			case inner == "{}" || inner == "{+}" || inner == "{f}" || inner == "{+f}":
				val = it.output
			default:
				// Field extraction (e.g. {1}, {2..3}, {-1}).
				expr := strings.TrimPrefix(strings.TrimSuffix(inner, "}"), "{")
				expr = strings.TrimLeft(expr, "+fnrs*")
				if nth, err := splitNth(expr); err == nil {
					tokens := Tokenize(it.output, delim)
					val = strings.TrimSpace(JoinTokens(Transform(tokens, nth)))
				} else {
					val = it.output
				}
			}
			if !flags.file && !flags.raw {
				val = quoteHostArg(val)
			}
			vals = append(vals, val)
		}
		if flags.file {
			if s.callbacks.CreateTempFile == nil {
				expandErr = errors.New("placeholder temp file refused: no temp storage callback configured")
				return ""
			}
			var buf bytes.Buffer
			for _, v := range vals {
				buf.WriteString(v)
				buf.WriteString(sep)
			}
			path, err := s.callbacks.CreateTempFile(buf.Bytes())
			if err != nil {
				expandErr = err
				return ""
			}
			createdTemps = append(createdTemps, path)
			s.mu.Lock()
			s.tempFiles = append(s.tempFiles, path)
			s.mu.Unlock()
			return quoteHostArg(path)
		}
		return strings.Join(vals, " ")
	})
	return replaced, createdTemps, expandErr
}

func (s *HostSession) cleanupTempFiles(paths []string) {
	if len(paths) == 0 || s.callbacks.RemoveTempFile == nil {
		return
	}
	removeSet := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		removeSet[p] = struct{}{}
		_ = s.callbacks.RemoveTempFile(p)
	}
	s.mu.Lock()
	kept := s.tempFiles[:0]
	for _, p := range s.tempFiles {
		if _, gone := removeSet[p]; !gone {
			kept = append(kept, p)
		}
	}
	s.tempFiles = kept
	s.mu.Unlock()
}

func quoteHostArg(val string) string {
	return "'" + strings.ReplaceAll(val, "'", `'\''`) + "'"
}

func (s *HostSession) sessionEnv() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionEnvLocked()
}

func (s *HostSession) sessionEnvLocked() map[string]string {
	out := make(map[string]string, len(s.env)+6)
	for k, v := range s.env {
		out[k] = v
	}
	out["FZF_QUERY"] = s.query
	out["FZF_MATCH_COUNT"] = strconv.Itoa(len(s.matched))
	out["FZF_TOTAL_COUNT"] = strconv.Itoa(len(s.allRecords))
	out["FZF_SELECT_COUNT"] = strconv.Itoa(len(s.selected))
	out["FZF_PROMPT"] = s.prompt
	if s.listenAddr != "" {
		out["FZF_PORT"] = s.listenAddr
	}
	return out
}

func (s *HostSession) refilterLocked() {
	matcher, err := NewHostMatcher(s.opts, s.query)
	if err != nil {
		return
	}
	slab := NewHostSlab()
	var ansiState *HostANSIState
	if s.opts.Ansi {
		ansiState = &HostANSIState{}
	}
	matched := make([]hostMatchedItem, 0, len(s.allRecords))
	for i, raw := range s.allRecords {
		res := matcher.Match(raw, int32(i), slab, ansiState)
		if !res.Matched {
			continue
		}
		matched = append(matched, hostMatchedItem{
			raw:     raw,
			display: res.Output,
			output:  res.Output,
			index:   res.Index,
			sortKey: res.SortKey,
		})
	}
	if matcher.ShouldSort() {
		tac := matcher.Tac()
		slices.SortStableFunc(matched, func(a, b hostMatchedItem) int {
			if a.sortKey != b.sortKey {
				if a.sortKey < b.sortKey {
					return -1
				}
				return 1
			}
			if tac {
				if a.index > b.index {
					return -1
				}
				if a.index < b.index {
					return 1
				}
				return 0
			}
			if a.index < b.index {
				return -1
			}
			if a.index > b.index {
				return 1
			}
			return 0
		})
	} else if matcher.Tac() {
		slices.Reverse(matched)
	}
	s.matched = matched
	if len(s.matched) == 0 {
		s.cursorIdx = 0
	} else if s.cursorIdx >= len(s.matched) {
		s.cursorIdx = len(s.matched) - 1
	}
}

func (s *HostSession) selectedItemsLocked() []hostMatchedItem {
	if len(s.selected) == 0 {
		return nil
	}
	type ordered struct {
		order int
		item  hostMatchedItem
	}
	byIdx := make(map[int32]hostMatchedItem, len(s.matched))
	for _, m := range s.matched {
		byIdx[m.index] = m
	}
	var list []ordered
	for idx, ord := range s.selected {
		if m, ok := byIdx[idx]; ok {
			list = append(list, ordered{order: ord, item: m})
		} else if int(idx) >= 0 && int(idx) < len(s.allRecords) {
			list = append(list, ordered{
				order: ord,
				item:  hostMatchedItem{raw: s.allRecords[idx], output: string(s.allRecords[idx]), index: idx},
			})
		}
	}
	slices.SortFunc(list, func(a, b ordered) int {
		if a.order < b.order {
			return -1
		}
		if a.order > b.order {
			return 1
		}
		return 0
	})
	out := make([]hostMatchedItem, 0, len(list))
	for _, e := range list {
		out = append(out, e.item)
	}
	return out
}

func (s *HostSession) printSepLocked() string {
	if s.opts.PrintZero {
		return "\x00"
	}
	return "\n"
}

func (s *HostSession) buildAcceptOutputLocked(expectKey string) string {
	sep := s.printSepLocked()
	var b strings.Builder
	if s.opts.PrintQuery {
		b.WriteString(s.query)
		b.WriteString(sep)
	}
	if len(s.opts.Options.Expect) > 0 {
		b.WriteString(expectKey)
		b.WriteString(sep)
	}
	items := s.selectedItemsLocked()
	if len(items) == 0 && s.cursorIdx >= 0 && s.cursorIdx < len(s.matched) {
		items = []hostMatchedItem{s.matched[s.cursorIdx]}
	}
	for _, it := range items {
		b.WriteString(it.output)
		b.WriteString(sep)
	}
	return b.String()
}

func (s *HostSession) listHeightLocked() int {
	h := s.rows - 2 // prompt + info line
	if s.header != "" {
		h -= strings.Count(s.header, "\n") + 1
	}
	if s.previewShown && s.previewText != "" {
		h = max(1, h/2)
	}
	return max(1, h)
}

func (s *HostSession) render() {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return
	}
	cols := s.cols
	rows := s.rows
	prompt := s.prompt
	query := s.query
	pointer := s.pointer
	marker := s.marker
	ellipsis, tabstop := s.ellipsis, s.tabstop
	header := s.header
	matched := slices.Clone(s.matched)
	total := len(s.allRecords)
	cursorIdx := s.cursorIdx
	selected := make(map[int32]int, len(s.selected))
	for k, v := range s.selected {
		selected[k] = v
	}
	previewShown := s.previewShown
	previewText := s.previewText
	listH := s.listHeightLocked()
	s.mu.Unlock()

	var buf strings.Builder
	// Clear screen and move cursor home.
	buf.WriteString("\x1b[2J\x1b[H")

	lines := make([]string, 0, rows)
	// Prompt line.
	lines = append(lines, truncateCols(prompt+query, cols))
	// Info line.
	info := fmt.Sprintf("  %d/%d", len(matched), total)
	if len(selected) > 0 {
		info += fmt.Sprintf(" (%d)", len(selected))
	}
	lines = append(lines, truncateCols(info, cols))
	// Optional header.
	if header != "" {
		for _, hl := range strings.Split(header, "\n") {
			lines = append(lines, truncateCols("  "+hl, cols))
		}
	}

	// Visible candidate window.
	start := 0
	if cursorIdx >= listH {
		start = cursorIdx - listH + 1
	}
	end := min(len(matched), start+listH)
	blankPointer := strings.Repeat(" ", util.StringWidth(pointer))
	blankMarker := strings.Repeat(" ", util.StringWidth(marker))
	for i := start; i < end && len(lines) < rows; i++ {
		item := matched[i]
		ptr := blankPointer
		if i == cursorIdx {
			ptr = pointer
		}
		mk := blankMarker
		if _, ok := selected[item.index]; ok {
			mk = marker
		}
		lines = append(lines, hostCandidateLine(ptr+mk+" ", item.display, cols, ellipsis, tabstop))
	}

	// Optional preview pane below list.
	if previewShown && previewText != "" && len(lines) < rows {
		lines = append(lines, truncateCols(strings.Repeat("-", min(cols, 40)), cols))
		for _, pl := range strings.Split(previewText, "\n") {
			if len(lines) >= rows {
				break
			}
			lines = append(lines, truncateCols(pl, cols))
		}
	}

	for i, line := range lines {
		if i > 0 {
			buf.WriteString("\r\n")
		}
		buf.WriteString(line)
	}
	// Position cursor at end of query on row 1.
	cursorCol := min(cols, len([]rune(prompt))+len([]rune(query))+1)
	buf.WriteString(fmt.Sprintf("\x1b[1;%dH", cursorCol))

	_, _ = s.out.WriteString(buf.String())
}

// hostCandidateLine clips only the displayed item. The gutter and the record
// used for selection are independent of the available display width.
func hostCandidateLine(gutter, display string, cols int, ellipsis string, tabstop int) string {
	room := cols - util.StringWidth(gutter)
	if room <= 0 {
		return truncateCols(gutter, cols)
	}
	// fzf measures tab stops from the start of the item, not the gutter.
	suffix, reserved := util.Truncate(ellipsis, room)
	var item strings.Builder
	clusters := uniseg.NewGraphemes(display)
	used, clipped := 0, 0
	for clusters.Next() {
		text := clusters.Str()
		width := clusters.Width()
		if text == "\t" {
			width = tabstop - used%tabstop
		}
		if width > room-used {
			return gutter + item.String()[:clipped] + string(suffix)
		}
		if text == "\t" {
			text = strings.Repeat(" ", width)
		}
		item.WriteString(text)
		used += width
		if used <= room-reserved {
			clipped = item.Len()
		}
	}
	return gutter + item.String()
}

func hostEllipsis(opts *Options) string {
	ellipsis := "··"
	if opts.Ellipsis != nil {
		ellipsis = *opts.Ellipsis
	} else if !opts.Unicode {
		ellipsis = ".."
	}
	return ellipsis
}

func truncateCols(line string, cols int) string {
	if cols <= 0 {
		return ""
	}
	clipped, _ := util.Truncate(line, cols)
	return string(clipped)
}

func parseTerminalInputEvents(data []byte) []tui.Event {
	var events []tui.Event
	for i := 0; i < len(data); {
		b := data[i]
		if b == 0x1b {
			if i+2 < len(data) && data[i+1] == '[' {
				switch data[i+2] {
				case 'A':
					events = append(events, tui.Up.AsEvent())
					i += 3
					continue
				case 'B':
					events = append(events, tui.Down.AsEvent())
					i += 3
					continue
				case 'C':
					events = append(events, tui.Right.AsEvent())
					i += 3
					continue
				case 'D':
					events = append(events, tui.Left.AsEvent())
					i += 3
					continue
				case 'H':
					events = append(events, tui.Home.AsEvent())
					i += 3
					continue
				case 'F':
					events = append(events, tui.End.AsEvent())
					i += 3
					continue
				case 'Z':
					events = append(events, tui.ShiftTab.AsEvent())
					i += 3
					continue
				case '3', '5', '6':
					if i+3 < len(data) && data[i+3] == '~' {
						switch data[i+2] {
						case '3':
							events = append(events, tui.Delete.AsEvent())
						case '5':
							events = append(events, tui.PageUp.AsEvent())
						case '6':
							events = append(events, tui.PageDown.AsEvent())
						}
						i += 4
						continue
					}
				}
			}
			events = append(events, tui.Esc.AsEvent())
			i++
			continue
		}
		switch b {
		case '\r':
			events = append(events, tui.Enter.AsEvent())
			i++
		case '\n':
			events = append(events, tui.CtrlJ.AsEvent())
			i++
		case '\t':
			events = append(events, tui.Tab.AsEvent())
			i++
		case 0x7f:
			events = append(events, tui.Backspace.AsEvent())
			i++
		case 0x01:
			events = append(events, tui.CtrlA.AsEvent())
			i++
		case 0x02:
			events = append(events, tui.CtrlB.AsEvent())
			i++
		case 0x03:
			events = append(events, tui.CtrlC.AsEvent())
			i++
		case 0x04:
			events = append(events, tui.CtrlD.AsEvent())
			i++
		case 0x05:
			events = append(events, tui.CtrlE.AsEvent())
			i++
		case 0x06:
			events = append(events, tui.CtrlF.AsEvent())
			i++
		case 0x07:
			events = append(events, tui.CtrlG.AsEvent())
			i++
		case 0x08:
			events = append(events, tui.CtrlH.AsEvent())
			i++
		case 0x0b:
			events = append(events, tui.CtrlK.AsEvent())
			i++
		case 0x0c:
			events = append(events, tui.CtrlL.AsEvent())
			i++
		case 0x0e:
			events = append(events, tui.CtrlN.AsEvent())
			i++
		case 0x0f:
			events = append(events, tui.CtrlO.AsEvent())
			i++
		case 0x10:
			events = append(events, tui.CtrlP.AsEvent())
			i++
		case 0x11:
			events = append(events, tui.CtrlQ.AsEvent())
			i++
		case 0x12:
			events = append(events, tui.CtrlR.AsEvent())
			i++
		case 0x13:
			events = append(events, tui.CtrlS.AsEvent())
			i++
		case 0x14:
			events = append(events, tui.CtrlT.AsEvent())
			i++
		case 0x15:
			events = append(events, tui.CtrlU.AsEvent())
			i++
		case 0x16:
			events = append(events, tui.CtrlV.AsEvent())
			i++
		case 0x17:
			events = append(events, tui.CtrlW.AsEvent())
			i++
		case 0x18:
			events = append(events, tui.CtrlX.AsEvent())
			i++
		case 0x19:
			events = append(events, tui.CtrlY.AsEvent())
			i++
		case 0x1a:
			events = append(events, tui.CtrlZ.AsEvent())
			i++
		default:
			r, size := utf8.DecodeRune(data[i:])
			if r != utf8.RuneError || size > 0 {
				events = append(events, tui.Key(r))
				i += max(1, size)
			} else {
				i++
			}
		}
	}
	return events
}
