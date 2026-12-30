// Package logscli is the capture log viewer pw-logs runs.
package logscli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/logview"
	"github.com/lycaon/lycaon/internal/logview/tui"
)

func usage(prog string) string {
	return fmt.Sprintf(`usage: %s [command] [flags]

Human-friendly viewer over a full-debug capture (default: the latest session at
%s/). Run ./task den:sidecar:full-debug to capture, or enable Settings → Full
debug logging.

On an interactive terminal, a bare invocation opens the browser at the list of
all captured sessions; drill in to one session, to each agent (coordinator +
workers with their outcome), to each turn, to the prompt behind it.
Piped/redirected, it prints the capture list (or a session summary when --dir
names one).

commands:
  (none)         browser (TUI) on a TTY, else the capture list
  tui            force the interactive browser
  follow         live tail -f of the running session: tools/results/spawns as
                 they happen (--json to pipe, --agent <type> to filter)
  captures       list every captured session (newest first)
  session        summary for one capture: agents, outcomes, turn/token counts
  outcomes       session outcomes from a diagnostics bundle (--file PATH --session ID)
  timeline       combined narrative: reasoning, tools, nudges, outcomes (chronological)
  problems       everything that went wrong: failures, rejections, errors
  tools          an agent's tool calls — --agent <id|type> (or all agents)
  prompt [N]     full transcript of LLM call N (default: last call)
  llm            compact list of LLM calls
  http           HTTP request log, status-colored
  sse            SSE event stream
  den-perf       Den main-thread stall/perf log
  sessions       coordinator/worker topology tree
  overview       raw volume dashboard (LLM/HTTP/SSE totals)
  dump           annotated synthetic coordinator prompt (templates/fixtures)
  config         view or change settings (get|set|path|edit)

common flags:
  --dir PATH       capture directory or session name (default: latest)
  --file PATH|-    read one stream from a JSONL file or stdin (-) instead of a capture
  --list           list available capture sessions (newest first), then exit
  --color MODE     auto|always|never (default from config)
  --no-color       shorthand for --color never
  --unescape-html  decode HTML entities in captured content
  --json           emit raw JSONL records (llm|http|sse|den-perf), for piping into jq
  -f, --follow     stream newly-captured rows (llm|http|sse|den-perf), tail -f style

filters (llm):     --session ID  --agent NAME  --surface NAME  -n N
prompt flags:      --no-system  --head N  --tools  --raw
http flags:        --errors  -n N
sse flags:         --topic NAME  -n N
dump flags:        --fixture NAME  --session ID  --previous-family FAMILY  --verify`, prog, debugpaths.LatestLabel())
}

// flags holds the parsed common + per-command flags for the logs viewer.
type flags struct {
	dir      string
	file     string
	color    string
	noColor  bool
	unescape bool
	json     bool
	follow   bool
	session  string
	agent    string
	surface  string
	topic    string
	previous string
	fixture  string
	verify   bool
	limit    int
	head     int
	errors   bool
	noSys    bool
	tools    bool
	raw      bool
	list     bool
	pos      []string // positional args (e.g. the prompt index, config key/value)
}

// Run is the logs viewer entrypoint. prog is the argv0 shown in usage.
func Run(prog string, args []string) error {
	return runWithFollowHooks(os.Stdout, defaultFollowHooks(), prog, args)
}

func runWithOptions(stdout io.Writer, wait func() bool, prog string, args []string) error {
	return runWithFollowHooks(stdout, followHooks{waitIdle: wait}, prog, args)
}

func runWithFollowHooks(stdout io.Writer, hooks followHooks, prog string, args []string) error {
	hooks = hooks.withDefaults()
	u := usage(prog)
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, _ = fmt.Fprintln(stdout, u)
		return nil
	}

	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		args = args[1:]
	}

	f, err := parseFlags(args)
	if err != nil {
		return err
	}

	if sub == "outcomes" {
		return printOutcomes(stdout, f.file, f.session)
	}
	cfg, err := logview.LoadConfig()
	if err != nil {
		return err
	}

	if sub == "config" {
		return runConfig(prog, f, cfg)
	}
	if f.list {
		return listCaptures()
	}

	d := f.display(cfg)
	out := bufio.NewWriter(stdout)
	defer func() { _ = out.Flush() }()

	// dump renders synthetic prompts from templates and needs no capture.
	if sub == "dump" {
		return runDump(out, f)
	}

	switch sub {
	case "":
		if isTerminalWriter(stdout) {
			return tui.Run(f.tuiConfig(cfg), f.dir)
		}
		if f.dir != "" {
			capt, err := logview.Resolve(f.dir)
			if err != nil {
				return err
			}
			return runSession(out, capt, d)
		}
		return runCaptures(out, d)
	case "tui":
		return tui.Run(f.tuiConfig(cfg), f.dir)
	case "captures":
		return runCaptures(out, d)
	case "session":
		capt, err := logview.Resolve(f.dir)
		if err != nil {
			return err
		}
		return runSession(out, capt, d)
	case "problems":
		capt, err := logview.Resolve(f.dir)
		if err != nil {
			return err
		}
		tree, err := capt.SessionTree()
		if err != nil {
			return err
		}
		httpRecs, err := capt.HTTP()
		if err != nil {
			return err
		}
		denPerf, err := capt.DenPerf()
		if err != nil {
			return err
		}
		return d.RenderProblems(out, logview.CollectProblems(tree, httpRecs, denPerf))
	case "overview":
		capt, err := logview.Resolve(f.dir)
		if err != nil {
			return err
		}
		return d.RenderOverview(out, capt)
	case "follow":
		return runFollow(out, f, d, hooks)
	case "timeline":
		return runTimeline(out, f, d)
	case "tools":
		return runTools(out, f, d)
	case "prompt":
		return runPrompt(out, f, d)
	case "llm":
		return runLLM(out, f, d, hooks)
	case "http":
		return runHTTP(out, f, d, hooks)
	case "sse":
		return runSSE(out, f, d, hooks)
	case "den-perf":
		return runDenPerf(out, f, d, hooks)
	case "sessions":
		capt, err := logview.Resolve(f.dir)
		if err != nil {
			return err
		}
		recs, err := capt.Sessions()
		if err != nil {
			return err
		}
		return d.RenderSessions(out, recs)
	default:
		return fmt.Errorf("unknown logs command %q\n\n%s", sub, u)
	}
}

func runLLM(out *bufio.Writer, f flags, d logview.Display, hooks followHooks) error {
	if f.follow && f.file == "" {
		return followLLM(out, f, d, hooks)
	}
	recs, err := loadStream[logview.LLMRecord](f, func(c *logview.Capture) ([]logview.LLMRecord, error) { return c.LLM() })
	if err != nil {
		return err
	}
	if f.json {
		return writeJSONL(out, f.filter().LLMRecords(recs))
	}
	return d.RenderLLMList(out, recs, f.filter())
}

func runHTTP(out *bufio.Writer, f flags, d logview.Display, hooks followHooks) error {
	if f.follow && f.file == "" {
		path, err := resolveCapturePath(f, func(c *logview.Capture) string { return c.HTTPPath })
		if err != nil {
			return err
		}
		return followRows(out, path, f.json, f.limit, f.followFilter().HTTPRecords, d.HTTPRow, hooks)
	}
	recs, err := loadStream[logview.HTTPRecord](f, func(c *logview.Capture) ([]logview.HTTPRecord, error) { return c.HTTP() })
	if err != nil {
		return err
	}
	if f.json {
		return writeJSONL(out, f.filter().HTTPRecords(recs))
	}
	return d.RenderHTTP(out, recs, f.filter())
}

func runSSE(out *bufio.Writer, f flags, d logview.Display, hooks followHooks) error {
	if f.follow && f.file == "" {
		path, err := resolveCapturePath(f, func(c *logview.Capture) string { return c.SSEPath })
		if err != nil {
			return err
		}
		return followRows(out, path, f.json, f.limit, f.followFilter().SSERecords, d.SSERow, hooks)
	}
	recs, err := loadStream[logview.SSERecord](f, func(c *logview.Capture) ([]logview.SSERecord, error) { return c.SSE() })
	if err != nil {
		return err
	}
	if f.json {
		return writeJSONL(out, f.filter().SSERecords(recs))
	}
	return d.RenderSSE(out, recs, f.filter())
}

func runDenPerf(out *bufio.Writer, f flags, d logview.Display, hooks followHooks) error {
	if f.follow && f.file == "" {
		path, err := resolveCapturePath(f, func(c *logview.Capture) string { return c.DenPerfPath })
		if err != nil {
			return err
		}
		return followRows(out, path, f.json, f.limit, nil, d.DenPerfRow, hooks)
	}
	recs, err := loadStream[logview.DenPerfRecord](f, func(c *logview.Capture) ([]logview.DenPerfRecord, error) { return c.DenPerf() })
	if err != nil {
		return err
	}
	if f.json {
		return writeJSONL(out, recs)
	}
	return d.RenderDenPerf(out, recs, 0)
}

func runPrompt(out *bufio.Writer, f flags, d logview.Display) error {
	recs, err := loadStream[logview.LLMRecord](f, func(c *logview.Capture) ([]logview.LLMRecord, error) { return c.LLM() })
	if err != nil {
		return err
	}
	index := 0
	if len(f.pos) > 0 {
		n, err := strconv.Atoi(f.pos[0])
		if err != nil {
			return fmt.Errorf("prompt index must be a number, got %q", f.pos[0])
		}
		index = n
	}
	rec, resolved, err := logview.SelectCall(recs, index)
	if err != nil {
		return err
	}
	if f.raw || f.json {
		return logview.WriteRawCall(out, rec)
	}
	return d.RenderPrompt(out, rec, resolved, logview.PromptOptions{
		HideSystem: f.noSys,
		HeadLines:  f.head,
		ShowTools:  f.tools,
	})
}

func runSession(out *bufio.Writer, capt *logview.Capture, d logview.Display) error {
	tree, err := capt.SessionTree()
	if err != nil {
		return err
	}
	return d.RenderSessionSummary(out, tree)
}

// runFollow streams a unified, live event tail of the newest running session —
// session/spawn/tool/result/done/reject events as they happen — re-attaching to the
// newest capture if the sidecar restarts. Ctrl-C to stop. --json emits one event
// per line; --agent filters to one agent type.
func runFollow(out *bufio.Writer, f flags, d logview.Display, hooks followHooks) error {
	hooks = hooks.withDefaults()
	enc := json.NewEncoder(out)
	eng := logview.NewFollowEngine()
	var (
		curDir   string
		llmTail  *logview.Tailer[logview.LLMRecord]
		sessTail *logview.Tailer[logview.SessionRecord]
	)
	for {
		if newest, err := logview.NewestCapture(); err == nil && newest.Dir != curDir {
			curDir = newest.Dir
			eng, llmTail, sessTail = logview.AttachFollow(newest.LLMPath, newest.SessionsPath, logview.DefaultPrimeBytes)
			fmt.Fprintf(os.Stderr, "— following %s (Ctrl-C to stop) —\n", filepathBaseCLI(newest.Dir))
		}

		var events []logview.Event
		if sessTail != nil {
			if recs, err := sessTail.Poll(); err == nil {
				events = append(events, eng.SessionEvents(recs)...)
			}
			if recs, err := llmTail.Poll(); err == nil {
				events = append(events, eng.LLMEvents(recs)...)
			}
		}
		sort.SliceStable(events, func(i, j int) bool { return events[i].Time.Before(events[j].Time) })
		for _, ev := range events {
			if f.agent != "" && ev.Agent != f.agent {
				continue
			}
			if f.json {
				if err := enc.Encode(ev); err != nil {
					return err
				}
			} else {
				if _, err := fmt.Fprintln(out, d.EventLine(ev)); err != nil {
					return err
				}
			}
		}
		if err := out.Flush(); err != nil {
			return err
		}
		if !hooks.waitIdle() {
			return nil
		}
	}
}

func filepathBaseCLI(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// runTimeline prints the combined session timeline — every agent's reasoning,
// tools, nudges, and outcomes in chronological order (the static form of `follow`).
func runTimeline(out *bufio.Writer, f flags, d logview.Display) error {
	capt, err := logview.Resolve(f.dir)
	if err != nil {
		return err
	}
	sessions, err := capt.Sessions()
	if err != nil {
		return err
	}
	llm, err := capt.LLM()
	if err != nil {
		return err
	}
	denPerf, err := capt.DenPerf()
	if err != nil {
		return err
	}
	events := logview.BuildEventLog(sessions, llm, denPerf)
	if f.json {
		enc := json.NewEncoder(out)
		for _, ev := range events {
			if err := enc.Encode(ev); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ev := range events {
		fmt.Fprintln(out, d.EventLine(ev))
	}
	return nil
}

// runTools lists an agent's tool calls. Select the agent with --agent <id|type>
// (session-id prefix, or agent type); omit it to list every agent's tools.
func runTools(out *bufio.Writer, f flags, d logview.Display) error {
	capt, err := logview.Resolve(f.dir)
	if err != nil {
		return err
	}
	tree, err := capt.SessionTree()
	if err != nil {
		return err
	}
	sel := strings.TrimSpace(f.agent)
	if sel == "" {
		sel = strings.TrimSpace(f.session)
	}
	agents := selectToolAgents(tree, sel)
	if len(agents) == 0 {
		return fmt.Errorf("no agent matches %q; try the sessions command", sel)
	}

	if f.json {
		enc := json.NewEncoder(out)
		for _, a := range agents {
			for _, e := range a.ToolEvents() {
				if err := enc.Encode(toolJSON{AgentType: a.AgentType, SessionID: a.SessionID, ToolEvent: e}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i, a := range agents {
		if i > 0 {
			fmt.Fprintln(out)
		}
		if err := d.RenderTools(out, a, a.ToolEvents()); err != nil {
			return err
		}
	}
	return nil
}

type toolJSON struct {
	AgentType string `json:"agent_type"`
	SessionID string `json:"session_id"`
	logview.ToolEvent
}

// selectToolAgents resolves the --agent selector: empty = all agents, a session-id
// prefix = that one agent, otherwise an agent-type match.
func selectToolAgents(tree *logview.SessionTree, sel string) []*logview.Agent {
	if sel == "" {
		return tree.Agents
	}
	var byType []*logview.Agent
	for _, a := range tree.Agents {
		if strings.HasPrefix(a.SessionID, sel) {
			return []*logview.Agent{a}
		}
		if a.AgentType == sel {
			byType = append(byType, a)
		}
	}
	return byType
}

func runCaptures(out *bufio.Writer, d logview.Display) error {
	summaries, err := logview.ListCaptureSummaries()
	if err != nil {
		return err
	}
	return d.RenderCaptureList(out, summaries)
}

// loadStream returns records either from --file/stdin or from the resolved capture.
func loadStream[T any](f flags, fromCapture func(*logview.Capture) ([]T, error)) ([]T, error) {
	if f.file != "" {
		rc, err := openInput(f.file)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		return logview.ReadJSONL[T](rc)
	}
	capt, err := logview.Resolve(f.dir)
	if err != nil {
		return nil, err
	}
	return fromCapture(capt)
}

func resolveCapturePath(f flags, pick func(*logview.Capture) string) (string, error) {
	capt, err := logview.Resolve(f.dir)
	if err != nil {
		return "", err
	}
	return pick(capt), nil
}

func openInput(path string) (io.ReadCloser, error) {
	if path == "-" {
		return io.NopCloser(os.Stdin), nil
	}
	return os.Open(path) // #nosec G304 -- operator names the JSONL file to view
}

func writeJSONL[T any](out *bufio.Writer, recs []T) error {
	enc := json.NewEncoder(out)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}

func isTerminalWriter(w io.Writer) bool {
	file, ok := w.(*os.File)
	return ok && file != nil && logview.IsTTY(file)
}

type followHooks struct {
	// shouldContinue is checked after each flushed chunk while draining so
	// callers can stop promptly without introducing an idle sleep.
	shouldContinue func() bool
	// waitIdle is called only when caught up to sleep before the next poll.
	waitIdle func() bool
}

func defaultFollowContinue() bool {
	return true
}

func defaultFollowWait() bool {
	time.Sleep(600 * time.Millisecond)
	return true
}

func defaultFollowHooks() followHooks {
	return followHooks{
		shouldContinue: defaultFollowContinue,
		waitIdle:       defaultFollowWait,
	}
}

func (h followHooks) withDefaults() followHooks {
	if h.shouldContinue == nil {
		h.shouldContinue = defaultFollowContinue
	}
	if h.waitIdle == nil {
		h.waitIdle = defaultFollowWait
	}
	return h
}

func (f flags) followFilter() logview.Filter {
	flt := f.filter()
	flt.Limit = 0
	return flt
}

var (
	followChunkBytes     = logview.DefaultFollowChunkBytes
	followChunkRecords   = logview.DefaultFollowChunkRecords
	followOnBacklogChunk func()
)

// followStream drains existing records up to the captured initial extent to
// honor -n with bounded retention, then drains subsequent live chunks without
// sleeping while more bytes remain and sleeps only when caught up.
func followStream[T, Item any](
	out *bufio.Writer,
	path string,
	limit int,
	selectItems func([]T) []Item,
	onReset func(),
	emit func([]Item) error,
	hooks followHooks,
) error {
	hooks = hooks.withDefaults()
	t := logview.NewTailer[T](path, true)

	var initialExtent int64
	if info, err := os.Stat(path); err == nil {
		initialExtent = info.Size()
	}

	var backlog []Item
	inBacklog := initialExtent > 0

	for {
		if inBacklog {
			fresh, st, err := t.PollChunkUpTo(followChunkBytes, followChunkRecords, initialExtent)
			if err != nil {
				return err
			}
			if st.Reset {
				if onReset != nil {
					onReset()
				}
				backlog = nil
				inBacklog = false
				if err := emit(selectItems(fresh)); err != nil {
					return err
				}
				if err := out.Flush(); err != nil {
					return err
				}
				if st.More || st.FileSize > st.Offset {
					if !hooks.shouldContinue() {
						return nil
					}
					continue
				}
				if !hooks.waitIdle() {
					return nil
				}
				continue
			}

			items := selectItems(fresh)
			if limit > 0 {
				backlog = append(backlog, items...)
				if len(backlog) > limit {
					backlog = backlog[len(backlog)-limit:]
				}
			} else {
				if err := emit(items); err != nil {
					return err
				}
				if err := out.Flush(); err != nil {
					return err
				}
			}

			if st.Offset >= initialExtent || !st.More {
				inBacklog = false
				if len(backlog) > 0 {
					if err := emit(backlog); err != nil {
						return err
					}
					backlog = nil
				}
				if err := out.Flush(); err != nil {
					return err
				}
				if st.FileSize > st.Offset {
					if !hooks.shouldContinue() {
						return nil
					}
					continue
				}
				if !hooks.waitIdle() {
					return nil
				}
				continue
			}

			if followOnBacklogChunk != nil {
				followOnBacklogChunk()
			}
			if !hooks.shouldContinue() {
				return nil
			}
			continue
		}

		fresh, st, err := t.PollChunk(followChunkBytes, followChunkRecords)
		if err != nil {
			return err
		}
		if st.Reset && onReset != nil {
			onReset()
		}
		if err := emit(selectItems(fresh)); err != nil {
			return err
		}
		if err := out.Flush(); err != nil {
			return err
		}
		if st.More {
			if !hooks.shouldContinue() {
				return nil
			}
			continue
		}
		if !hooks.waitIdle() {
			return nil
		}
	}
}

// followLLM streams existing then newly-captured LLM rows from a single cursor,
// draining bounded chunks strictly up to the captured initial extent to honor -n
// with bounded retention, preserving global decoded indices matching `logs prompt N`,
// and resetting indices on file rotation/truncation.
func followLLM(out *bufio.Writer, f flags, d logview.Display, hooks followHooks) error {
	path, err := resolveCapturePath(f, func(c *logview.Capture) string { return c.LLMPath })
	if err != nil {
		return err
	}
	flt := f.followFilter()
	decoded := 0

	emitIndexed := func(items []logview.IndexedLLMRecord) error {
		if len(items) == 0 {
			return nil
		}
		if f.json {
			recs := make([]logview.LLMRecord, len(items))
			for i, item := range items {
				recs[i] = item.Record
			}
			return writeJSONL(out, recs)
		}
		for _, item := range items {
			if _, err := fmt.Fprintln(out, d.LLMRow(item.Index, item.Record)); err != nil {
				return err
			}
		}
		return nil
	}

	return followStream[logview.LLMRecord, logview.IndexedLLMRecord](
		out,
		path,
		f.limit,
		func(fresh []logview.LLMRecord) []logview.IndexedLLMRecord {
			selected := flt.SelectLLMRecords(fresh, decoded)
			decoded += len(fresh)
			return selected
		},
		func() { decoded = 0 },
		emitIndexed,
		hooks,
	)
}

// followRows streams existing then newly-captured rows from a single cursor in
// bounded chunks, applying -n strictly up to the captured initial extent via
// bounded retention and streaming subsequent live matches without limit.
func followRows[T any](out *bufio.Writer, path string, asJSON bool, limit int, filter func([]T) []T, render func(T) string, hooks followHooks) error {
	emit := func(recs []T) error {
		if len(recs) == 0 {
			return nil
		}
		if asJSON {
			return writeJSONL(out, recs)
		}
		for _, r := range recs {
			if _, err := fmt.Fprintln(out, render(r)); err != nil {
				return err
			}
		}
		return nil
	}

	return followStream[T, T](
		out,
		path,
		limit,
		func(fresh []T) []T {
			if filter != nil {
				return filter(fresh)
			}
			return fresh
		},
		nil,
		emit,
		hooks,
	)
}

// listCaptures prints the available capture session names newest-first; each can
// be passed to any logs command via --dir.
func listCaptures() error {
	names, err := logview.SessionDirs()
	if err != nil {
		return err
	}
	if len(names) == 0 {
		_, _ = fmt.Fprintln(os.Stdout, "no captures found — run ./task den:sidecar:full-debug first")
		return nil
	}
	for _, n := range names {
		_, _ = fmt.Fprintln(os.Stdout, n)
	}
	return nil
}

// display builds the render context from config with flag overrides applied.
func (f flags) display(cfg logview.Config) logview.Display {
	d := logview.NewDisplay(cfg, f.colorEnabled(cfg))
	if f.unescape {
		d.UnescapeHTML = true
	}
	return d
}

// tuiConfig folds flag overrides into the config the TUI launches with.
func (f flags) tuiConfig(cfg logview.Config) logview.Config {
	if f.unescape {
		cfg.UnescapeHTML = true
	}
	if f.follow {
		cfg.Follow = true
	}
	return cfg
}

func (f flags) colorEnabled(cfg logview.Config) bool {
	mode := cfg.Color
	if f.color != "" {
		mode = f.color
	}
	if f.noColor {
		mode = "never"
	}
	switch mode {
	case "always":
		return true
	case "never":
		return false
	default:
		return logview.IsTTY(os.Stdout)
	}
}

func (f flags) filter() logview.Filter {
	return logview.Filter{
		Session: f.session,
		Agent:   f.agent,
		Surface: f.surface,
		Topic:   f.topic,
		Limit:   f.limit,
		Errors:  f.errors,
	}
}

func parseFlags(args []string) (flags, error) {
	f := flags{}
	needValue := func(i int, name string) (string, error) {
		if i+1 >= len(args) {
			return "", fmt.Errorf("%s requires a value", name)
		}
		return args[i+1], nil
	}
	str := func(dst *string, i *int, name string) error {
		v, err := needValue(*i, name)
		if err != nil {
			return err
		}
		*dst, *i = v, *i+1
		return nil
	}
	num := func(dst *int, i *int, name string) error {
		v, err := needValue(*i, name)
		if err != nil {
			return err
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%s requires a number, got %q", name, v)
		}
		*dst, *i = n, *i+1
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		var err error
		switch a {
		case "--dir":
			err = str(&f.dir, &i, a)
		case "--file":
			err = str(&f.file, &i, a)
		case "--color":
			err = str(&f.color, &i, a)
		case "--session":
			err = str(&f.session, &i, a)
		case "--agent":
			err = str(&f.agent, &i, a)
		case "--surface":
			err = str(&f.surface, &i, a)
		case "--topic":
			err = str(&f.topic, &i, a)
		case "--previous-family":
			err = str(&f.previous, &i, a)
		case "--fixture":
			err = str(&f.fixture, &i, a)
		case "--verify":
			f.verify = true
		case "-n", "--limit":
			err = num(&f.limit, &i, a)
		case "--head":
			err = num(&f.head, &i, a)
		case "--no-color":
			f.noColor = true
		case "--unescape-html", "--unescape":
			f.unescape = true
		case "--json":
			f.json = true
		case "-f", "--follow":
			f.follow = true
		case "--list":
			f.list = true
		case "--errors":
			f.errors = true
		case "--no-system":
			f.noSys = true
		case "--tools":
			f.tools = true
		case "--raw":
			f.raw = true
		default:
			if strings.HasPrefix(a, "-") {
				return f, fmt.Errorf("unknown flag %q", a)
			}
			f.pos = append(f.pos, a)
		}
		if err != nil {
			return f, err
		}
	}
	return f, nil
}
