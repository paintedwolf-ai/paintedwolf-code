package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// rowSchema names the training row shape scripts/bialy/row.schema.json describes.
const rowSchema = "pw-decide-row/2"

// decideRow is one turn decision as a training example: the state the engine
// read, the candidates the turn offered, what the engine answered, and what
// the session then did.
type decideRow struct {
	Schema           string          `json:"schema"`
	Receipt          int64           `json:"receipt"`
	Session          string          `json:"session"`
	RootSession      string          `json:"root_session"`
	OpeningMessageID string          `json:"opening_message_id"`
	Host             string          `json:"host"`
	Surface          string          `json:"surface"`
	CatalogRevision  string          `json:"catalog_revision"`
	Project          string          `json:"project"`
	Model            string          `json:"model"`
	Partial          bool            `json:"partial"`
	Lang             string          `json:"lang"`
	Engine           rowEngine       `json:"engine"`
	Offered          rowOffered      `json:"offered"`
	State            json.RawMessage `json:"state"`
	Labels           rowLabels       `json:"labels"`
}

// rowEngine is what the engine did at the turn. A tool it preloaded and the
// session then called is not an independent label, so trainers read State.
type rowEngine struct {
	// State is answered or abstained.
	State     string   `json:"state"`
	Reason    string   `json:"reason"`
	Preloaded []string `json:"preloaded"`
}

type rowOffered struct {
	Floor    []string `json:"floor"`
	Loadable []string `json:"loadable"`
}

// rowRequest is one request_tools call with a free-text need: the loadable
// names it spells out, and the loadable tools first called after it and
// before the next request, which are what the need was for.
type rowRequest struct {
	Need  string   `json:"need"`
	Exact []string `json:"exact"`
	After []string `json:"after"`
}

type rowLabels struct {
	Tools           []string     `json:"tools"`
	Requests        []rowRequest `json:"requests"`
	RequestedNames  []string     `json:"requested_names"`
	RequestedGroups []string     `json:"requested_groups"`
	Skills          []string     `json:"skills"`
	// Kind is nil when it is not known: the turn did not complete, or the record
	// of its file changes is lost.
	Kind *string `json:"kind"`
}

type receiptDecisions struct {
	Turn       *turnload.Decision `json:"turn"`
	Floor      []string           `json:"floor"`
	Candidates *struct {
		Loadable []string `json:"loadable"`
	} `json:"candidates"`
}

func runDecideExport(args []string) error {
	fs := flag.NewFlagSet("decide export", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dbPath := fs.String("db", "", "path to the sidecar store.db (required)")
	outPath := fs.String("out", "", "output file (default stdout)")
	after := fs.Int64("after", 0, "export receipts with an id greater than this")
	retentionPath := fs.String("retention", "", "write compaction observation rows to this file")
	requestsPath := fs.String("requests", "", "write conversation usage rows to this file")
	rootsPath := fs.String("roots", "", "file of root session ids, one per line: export only those sessions and their workers")
	if err := parseStrictFlags(fs, args); err != nil {
		return exitCodeError{code: 2, err: err}
	}
	roots, rootsInfo, err := readRoots(*rootsPath)
	if err != nil {
		return exitCodeError{code: 2, err: err}
	}
	ctx := context.Background()
	// openReceiptStore requires a non-empty --db path (there is no implicit default DB).
	queries, closeDB, err := openReceiptStore(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer closeDB()

	inputs, err := collectExportInputs(*dbPath, *rootsPath, rootsInfo)
	if err != nil {
		return exitCodeError{code: 2, err: err}
	}
	specs := []exportOutputSpec{
		{flag: "--out", path: *outPath},
		{flag: "--retention", path: *retentionPath},
		{flag: "--requests", path: *requestsPath},
	}
	opened, cleanup, err := openAndVerifyExportOutputs(inputs, specs, openDecideOutput)
	if err != nil {
		return err
	}
	defer cleanup()

	out := io.Writer(os.Stdout)
	if f := opened["--out"]; f != nil {
		out = f
	}
	exporter := rowExporter{queries: queries, roots: roots, messages: map[string][]db.ListSessionMessagesRow{}, enc: json.NewEncoder(out)}
	if f := opened["--retention"]; f != nil {
		exporter.retention = json.NewEncoder(f)
	}
	if f := opened["--requests"]; f != nil {
		exporter.requests = json.NewEncoder(f)
	}
	if err := exporter.run(ctx, *after); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "exported %d rows (%d partial); skipped %d without candidates, %d outside --roots, %d without an opening message\n",
		exporter.exported, exporter.partial, exporter.noCandidates, exporter.outside, exporter.noOpening)
	return nil
}

type exportPathIdentity struct {
	label     string
	raw       string
	canonical string
	info      os.FileInfo
}

type exportOutputSpec struct {
	flag string
	path string
}

// resolveExistingPath resolves an existing path in kernel traversal order.
func resolveExistingPath(raw string) (string, error) {
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// resolveOutputPath resolves an output destination without falling back to lexical
// cleaning over untraversable parents or stripping a trailing directory separator.
// filepath.Split preserves volume/root prefixes (such as C:\ on Windows) without
// lexically collapsing ".." components.
func resolveOutputPath(raw string) (string, error) {
	if raw == "" || strings.HasSuffix(raw, string(os.PathSeparator)) || strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("invalid output file path %q", raw)
	}
	parent, base := filepath.Split(raw)
	if parent == "" {
		parent = "."
	}
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("invalid output file path %q", raw)
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	parentInfo, err := os.Stat(resolvedParent)
	if err != nil {
		return "", err
	}
	if !parentInfo.IsDir() {
		return "", fmt.Errorf("parent %q is not a directory", parent)
	}
	absParent, err := filepath.Abs(resolvedParent)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Clean(absParent), base), nil
}

func collectExportInputs(dbPath, rootsPath string, rootsInfo os.FileInfo) ([]exportPathIdentity, error) {
	var inputs []exportPathIdentity
	addInput := func(label, raw string, optional bool, existingInfo os.FileInfo) error {
		info := existingInfo
		if info == nil {
			var err error
			info, err = os.Stat(raw)
			if err != nil {
				if optional && errors.Is(err, os.ErrNotExist) {
					info = nil
				} else {
					return fmt.Errorf("stat %s %q: %w", label, raw, err)
				}
			}
		}
		var canonical string
		var err error
		if info != nil {
			canonical, err = resolveExistingPath(raw)
		} else {
			canonical, err = resolveOutputPath(raw)
		}
		if err != nil {
			return fmt.Errorf("resolve %s %q: %w", label, raw, err)
		}
		inputs = append(inputs, exportPathIdentity{label: label, raw: raw, canonical: canonical, info: info})
		return nil
	}
	if strings.TrimSpace(dbPath) != "" {
		if err := addInput("--db", dbPath, false, nil); err != nil {
			return nil, err
		}
		base := inputs[len(inputs)-1]
		bases := []string{dbPath}
		if base.canonical != "" && base.canonical != dbPath {
			bases = append(bases, base.canonical)
		}
		for _, b := range bases {
			for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
				if err := addInput("--db"+suffix, b+suffix, true, nil); err != nil {
					return nil, err
				}
			}
		}
	}
	if strings.TrimSpace(rootsPath) != "" {
		if err := addInput("--roots", rootsPath, false, rootsInfo); err != nil {
			return nil, err
		}
	}
	return inputs, nil
}

func matchesIdentity(a, b exportPathIdentity) bool {
	if a.canonical != "" && a.canonical == b.canonical {
		return true
	}
	if a.info != nil && b.info != nil && os.SameFile(a.info, b.info) {
		return true
	}
	return false
}

func openAndVerifyExportOutputs(
	inputs []exportPathIdentity,
	specs []exportOutputSpec,
	openFn func(path string, appendMode bool) (*os.File, error),
) (map[string]*os.File, func(), error) {
	// 1. Preflight every output before opening anything.
	var prepared []exportPathIdentity
	for _, spec := range specs {
		if spec.path == "" {
			continue
		}
		canonical, err := resolveOutputPath(spec.path)
		if err != nil {
			return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("resolve %s %q: %w", spec.flag, spec.path, err)}
		}
		linfo, lerr := os.Lstat(spec.path)
		var existingInfo os.FileInfo
		if lerr == nil {
			if linfo.Mode()&os.ModeSymlink != 0 {
				return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q must not be a symlink", spec.flag, spec.path)}
			}
			if !linfo.Mode().IsRegular() {
				return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q must be a regular file", spec.flag, spec.path)}
			}
			existingInfo = linfo
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("stat %s %q: %w", spec.flag, spec.path, lerr)}
		}
		candidate := exportPathIdentity{label: spec.flag, raw: spec.path, canonical: canonical, info: existingInfo}
		for _, inp := range inputs {
			if matchesIdentity(candidate, inp) {
				return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q conflicts with input %s", spec.flag, spec.path, inp.label)}
			}
		}
		for _, prev := range prepared {
			if matchesIdentity(candidate, prev) {
				return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q duplicates output %s", spec.flag, spec.path, prev.label)}
			}
		}
		prepared = append(prepared, candidate)
	}

	// 2. Open all outputs non-truncating (appendMode=true). Never delete on rollback
	//    because OpenWrite does not use O_EXCL and cannot prove exclusive creation.
	type openedHandle struct {
		id   exportPathIdentity
		file *os.File
	}
	var opened []openedHandle
	closeOpened := func() {
		for _, o := range opened {
			_ = o.file.Close()
		}
	}

	for _, p := range prepared {
		f, err := openFn(p.canonical, true)
		if err != nil {
			closeOpened()
			return nil, nil, err
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			closeOpened()
			return nil, nil, fmt.Errorf("stat opened %s %q: %w", p.label, p.raw, err)
		}
		if p.info != nil && !os.SameFile(p.info, fi) {
			_ = f.Close()
			closeOpened()
			return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q changed between validation and open", p.label, p.raw)}
		}
		p.info = fi
		opened = append(opened, openedHandle{id: p, file: f})
		if !fi.Mode().IsRegular() {
			closeOpened()
			return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q must be a regular file", p.label, p.raw)}
		}
	}

	// 3. Re-verify opened descriptor identities against inputs (preserving original input
	//    identities while also checking any newly materialized sidecars) and each other.
	var extraInputs []exportPathIdentity
	for _, inp := range inputs {
		info, err := os.Stat(inp.raw)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && strings.HasPrefix(inp.label, "--db-") {
				continue
			}
			closeOpened()
			return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("stat %s %q: %w", inp.label, inp.raw, err)}
		}
		if inp.info == nil || !os.SameFile(inp.info, info) {
			extraInputs = append(extraInputs, exportPathIdentity{label: inp.label, raw: inp.raw, canonical: inp.canonical, info: info})
		}
	}
	allInputs := make([]exportPathIdentity, 0, len(inputs)+len(extraInputs))
	allInputs = append(allInputs, inputs...)
	allInputs = append(allInputs, extraInputs...)
	for i, o := range opened {
		for _, inp := range allInputs {
			if inp.info != nil && os.SameFile(o.id.info, inp.info) {
				closeOpened()
				return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q conflicts with input %s", o.id.label, o.id.raw, inp.label)}
			}
		}
		for _, prev := range opened[:i] {
			if os.SameFile(o.id.info, prev.id.info) {
				closeOpened()
				return nil, nil, exitCodeError{code: 2, err: fmt.Errorf("%s %q duplicates output %s", o.id.label, o.id.raw, prev.id.label)}
			}
		}
	}

	// 4. Truncate each verified descriptor sequentially before writing.
	byFlag := make(map[string]*os.File, len(opened))
	for _, o := range opened {
		if err := o.file.Truncate(0); err != nil {
			closeOpened()
			return nil, nil, fmt.Errorf("truncate %s %q: %w", o.id.label, o.id.raw, err)
		}
		if _, err := o.file.Seek(0, io.SeekStart); err != nil {
			closeOpened()
			return nil, nil, fmt.Errorf("seek %s %q: %w", o.id.label, o.id.raw, err)
		}
		byFlag[o.id.label] = o.file
	}

	return byFlag, closeOpened, nil
}

func readRoots(path string) (map[string]bool, os.FileInfo, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, nil
	}
	f, err := os.Open(path) // #nosec G304 -- operator-selected input path
	if err != nil {
		return nil, nil, fmt.Errorf("open --roots: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat --roots: %w", err)
	}
	roots := map[string]bool{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if id := strings.TrimSpace(scanner.Text()); id != "" {
			roots[id] = true
		}
	}
	return roots, info, scanner.Err()
}

type rowExporter struct {
	queries   *db.Queries
	roots     map[string]bool
	messages  map[string][]db.ListSessionMessagesRow
	enc       *json.Encoder
	retention *json.Encoder
	requests  *json.Encoder

	exported, partial, noCandidates, outside, noOpening int
}

func (e *rowExporter) run(ctx context.Context, after int64) error {
	const page = 500
	for {
		receipts, err := e.queries.ListTurnReceiptContexts(ctx, db.ListTurnReceiptContextsParams{AfterID: after, RowLimit: page})
		if err != nil {
			return fmt.Errorf("list receipts: %w", err)
		}
		for _, r := range receipts {
			if err := e.export(ctx, r); err != nil {
				return err
			}
			after = r.ID
		}
		if len(receipts) < page {
			return nil
		}
	}
}

func (e *rowExporter) export(ctx context.Context, r db.ListTurnReceiptContextsRow) error {
	root := r.SessionID
	if r.ParentSessionID != "" {
		root = r.ParentSessionID
	}
	if e.roots != nil && !e.roots[root] {
		e.outside++
		return nil
	}
	var decisions receiptDecisions
	if err := json.Unmarshal([]byte(r.DecisionsJson), &decisions); err != nil {
		return fmt.Errorf("decode receipt %d decisions: %w", r.ID, err)
	}
	if e.retention != nil || e.requests != nil {
		msgs, err := e.sessionMessages(ctx, r.SessionID)
		if err != nil {
			return err
		}
		if err := e.exportCompactionObservations(ctx, r, root, msgs); err != nil {
			return err
		}
	}
	if decisions.Candidates == nil {
		e.noCandidates++
		return nil
	}
	msgs, err := e.sessionMessages(ctx, r.SessionID)
	if err != nil {
		return err
	}
	offered := rowOffered{Floor: orEmpty(decisions.Floor), Loadable: orEmpty(decisions.Candidates.Loadable)}
	labels, found := observedLabels(msgs, r.OpeningMessageID.String, offered.Loadable)
	if !found {
		e.noOpening++
		return nil
	}
	var state turnload.State
	_ = json.Unmarshal([]byte(r.StateJson), &state)
	row := decideRow{
		Schema: rowSchema, Receipt: r.ID, Session: r.SessionID, RootSession: root, OpeningMessageID: r.OpeningMessageID.String,
		Host: state.Host, Surface: r.SurfaceID, CatalogRevision: r.CatalogRevision, Project: r.ProjectName, Model: r.Model,
		Partial: store.TurnStatus(r.TurnStatus) != store.TurnStatusComplete, Lang: guessLang(state.User),
		Engine: receiptEngine(r, decisions.Turn), Offered: offered, State: json.RawMessage(r.StateJson),
	}
	// Only loadable tools are decisions; floor tools are always offered.
	loadable := nameSet(offered.Loadable)
	kept := labels.Tools[:0]
	for _, name := range labels.Tools {
		if loadable[name] {
			kept = append(kept, name)
		}
	}
	labels.Tools = kept
	row.Labels = labels
	if row.Partial {
		// A turn that did not complete never showed what it needed; its
		// request_tools needs are still observations.
		if len(labels.Requests) == 0 {
			return nil
		}
		row.Labels = rowLabels{Tools: []string{}, Requests: labels.Requests, RequestedNames: []string{}, RequestedGroups: []string{}, Skills: []string{}}
		e.partial++
	}
	e.exported++
	return e.enc.Encode(row)
}

func (e *rowExporter) sessionMessages(ctx context.Context, sessionID string) ([]db.ListSessionMessagesRow, error) {
	if msgs, ok := e.messages[sessionID]; ok {
		return msgs, nil
	}
	msgs, err := e.queries.ListSessionMessages(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list messages for %s: %w", sessionID, err)
	}
	e.messages[sessionID] = msgs
	return msgs, nil
}

func receiptEngine(r db.ListTurnReceiptContextsRow, turn *turnload.Decision) rowEngine {
	out := rowEngine{State: "answered", Reason: r.Reason, Preloaded: []string{}}
	if r.Abstained == 1 {
		out.State = "abstained"
	}
	if turn != nil {
		out.Preloaded = turn.ToolIDs()
	}
	return out
}

// observedLabels reads the turn a receipt belongs to: from its opening
// message to the next visible user message, collecting what the session did.
func observedLabels(msgs []db.ListSessionMessagesRow, openingMessageID string, loadable []string) (rowLabels, bool) {
	start := -1
	for i, m := range msgs {
		if m.ID == openingMessageID {
			start = i
			break
		}
	}
	if start < 0 {
		return rowLabels{}, false
	}
	cards := make([]turnload.ToolCard, 0, len(loadable))
	for _, name := range loadable {
		cards = append(cards, turnload.ToolCard{Name: name})
	}
	loadableSet := nameSet(loadable)
	out := rowLabels{Tools: []string{}, Requests: []rowRequest{}, RequestedNames: []string{}, RequestedGroups: []string{}, Skills: []string{}}
	called, changed, mayHaveChanged := map[string]bool{}, false, false
	for _, m := range msgs[start+1:] {
		if visibleUserRow(m) {
			break
		}
		result := rowResult(m)
		changed, mayHaveChanged = changed || result.ChangedFiles(), mayHaveChanged || result.MayHaveChangedFiles()
		if m.Role != string(api.MessageRoleAssistant) || !m.ToolCallsJson.Valid {
			continue
		}
		var calls []api.ToolCall
		if json.Unmarshal([]byte(m.ToolCallsJson.String), &calls) != nil {
			continue
		}
		for _, call := range calls {
			out.observe(call, cards, loadableSet)
			if loadableSet[call.Name] && !called[call.Name] {
				called[call.Name] = true
				if n := len(out.Requests); n > 0 {
					out.Requests[n-1].After = append(out.Requests[n-1].After, call.Name)
				}
			}
		}
	}
	if changed || !mayHaveChanged {
		kind := turnload.ObservedKind(out.Tools, changed)
		out.Kind = &kind
	}
	sort.Strings(out.Tools)
	return out, true
}

func (l *rowLabels) observe(call api.ToolCall, cards []turnload.ToolCard, loadable map[string]bool) {
	switch call.Name {
	case "request_tools":
		if need, _ := call.Args["need"].(string); strings.TrimSpace(need) != "" {
			need = strings.TrimSpace(need)
			l.Requests = append(l.Requests, rowRequest{Need: need, Exact: orEmpty(turnload.ExactNames(need, cards)), After: []string{}})
		}
		requests, _ := call.Args["requests"].([]any)
		for _, raw := range requests {
			req, _ := raw.(string)
			req = strings.TrimSpace(req)
			switch {
			case strings.HasPrefix(req, "#") && !contains(l.RequestedGroups, req):
				l.RequestedGroups = append(l.RequestedGroups, req)
			case loadable[req] && !contains(l.RequestedNames, req):
				l.RequestedNames = append(l.RequestedNames, req)
			}
		}
	case "skills_read":
		name, _ := call.Args["name"].(string)
		if _, resource := call.Args["resource"]; name != "" && !resource && !contains(l.Skills, name) {
			l.Skills = append(l.Skills, name)
		}
	default:
		if call.Name != "" && !contains(l.Tools, call.Name) {
			l.Tools = append(l.Tools, call.Name)
		}
	}
}

// rowResult is the tool result a message carries, or nil.
func rowResult(m db.ListSessionMessagesRow) *api.ToolResult {
	var result api.ToolResult
	if m.Role != string(api.MessageRoleTool) || json.Unmarshal([]byte(m.ToolResultJson.String), &result) != nil {
		return nil
	}
	return &result
}

func visibleUserRow(m db.ListSessionMessagesRow) bool {
	return m.Role == string(api.MessageRoleUser) && m.Origin == string(api.MessageOriginUser) && m.Visibility != string(api.MessageVisibilityInternal)
}

func guessLang(text string) string {
	for _, r := range text {
		if r > 0x024F && r != '’' && r != '—' && r != '…' {
			return "other"
		}
	}
	return "en"
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}
